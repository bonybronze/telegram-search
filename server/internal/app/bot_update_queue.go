package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

const (
	botUpdateClaimChatBatch = 64
	// Queue jobs may perform one or more Telegram API calls. Keep enough
	// consumers to drain a burst while the per-chat anti-reordering predicate
	// still guarantees sequential handling for each conversation.
	// Keep the database pressure bounded while still allowing independent
	// chats to be processed concurrently. A small fast lane below ensures a
	// fresh private/chat message is not blocked by historical backlog.
	botUpdateWorkerCount = 8
	// Keep a small fast lane for newly-arrived chats. The remaining workers
	// continue draining the queue from oldest to newest so historical work is
	// not starved while a large backlog is being processed.
	botUpdatePriorityWorkerCount = 2
	botUpdateLease               = 2 * time.Minute
	botUpdateMaxAttempts         = int64(5)
	botUpdateSettleDelay         = 250 * time.Millisecond
)

func botUpdateChatID(update Row) int64 {
	for _, key := range []string{"message", "edited_message", "channel_post", "edited_channel_post", "my_chat_member", "chat_member"} {
		if message := object(update[key]); len(message) > 0 {
			return integer(object(message["chat"])["id"])
		}
	}
	if callback := object(update["callback_query"]); len(callback) > 0 {
		if message := object(callback["message"]); len(message) > 0 {
			if id := integer(object(message["chat"])["id"]); id != 0 {
				return id
			}
		}
		return integer(object(callback["from"])["id"])
	}
	if query := object(update["inline_query"]); len(query) > 0 {
		return integer(object(query["from"])["id"])
	}
	if query := object(update["chosen_inline_result"]); len(query) > 0 {
		return integer(object(query["from"])["id"])
	}
	return 0
}

func (a *App) enqueueBotUpdate(ctx context.Context, update, bot Row, credentialVersion string) error {
	botID, updateID := integer(bot["id"]), integer(update["update_id"])
	if botID <= 0 || updateID <= 0 || credentialVersion == "" {
		return errors.New("Webhook 更新缺少机器人或更新编号")
	}
	if _, err := a.DB.ExecContext(ctx, `INSERT IGNORE INTO ts_bot_update_queue
		(bot_id,update_id,credential_version,bot_payload,update_payload,chat_id,state,not_before,created_at,updated_at)
		VALUES(?,?,?,?,?,?,'pending',?,?,?)`,
		botID, updateID, credentialVersion, encode(bot), encode(update), botUpdateChatID(update),
		time.Now().Add(botUpdateSettleDelay).UnixMilli(), now(), now()); err != nil {
		return err
	}
	return nil
}

func (a *App) botQueueStatus(botID int64) Row {
	if botID <= 0 {
		return Row{"pending": int64(0), "processing": int64(0), "dead": int64(0), "oldest_pending_seconds": int64(0)}
	}
	row, err := one(a.DB, `SELECT
		SUM(state='pending') AS pending,
		SUM(state='running') AS processing,
		SUM(state='dead') AS dead,
		COALESCE(GREATEST(0,UNIX_TIMESTAMP()-MIN(CASE WHEN state='pending' THEN UNIX_TIMESTAMP(created_at) END)),0) AS oldest_pending_seconds
		FROM ts_bot_update_queue WHERE bot_id=? AND state IN('pending','running','dead')`, botID)
	if err != nil || row == nil {
		return Row{"pending": int64(0), "processing": int64(0), "dead": int64(0), "oldest_pending_seconds": int64(0)}
	}
	for _, key := range []string{"pending", "processing", "dead", "oldest_pending_seconds"} {
		if row[key] == nil {
			row[key] = int64(0)
		}
	}
	return row
}

// claimBotUpdate claims the oldest eligible update by default. Passing true
// enables the fast lane, which chooses the newest eligible chat first so a
// newly-active private chat is not blocked behind unrelated historical
// backlog.
//
// Candidate discovery is bounded by distinct chats. The previous query ran a
// correlated anti-join for every queue row visited by the global ordering
// scan, which became expensive with a large queue history. We now select a
// bounded set of active chats, then use the chat/state indexes to lock and
// inspect only the oldest pending and running row for each chat.
//
// The variadic argument preserves the original call signature for tests and
// other callers while allowing workers to opt into the fast lane.
func (a *App) claimBotUpdate(ctx context.Context, botID int64, prioritizeLatest ...bool) (Row, error) {
	if botID <= 0 {
		return nil, nil
	}
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	at := time.Now().UnixMilli()
	orderBy := "MIN(eligible.update_id) ASC"
	if len(prioritizeLatest) > 0 && prioritizeLatest[0] {
		// Queue IDs are monotonically allocated at enqueue time and avoid
		// relying on Telegram update IDs from a previous bot credential.
		orderBy = "MAX(eligible.id) DESC"
	}
	// Keep due pending jobs and expired leases in separate branches so each
	// branch can use its state-specific eligibility index. Grouping here makes
	// the work proportional to active eligible queue rows, rather than running
	// a correlated anti-join for every row in the global ordering scan.
	candidateQuery := `SELECT eligible.chat_id
		FROM (
			SELECT chat_id,update_id,id FROM ts_bot_update_queue
			WHERE bot_id=? AND state='pending' AND not_before<=?
			UNION ALL
			SELECT chat_id,update_id,id FROM ts_bot_update_queue
			WHERE bot_id=? AND state='running' AND lease_until<=?
		) eligible
		GROUP BY eligible.chat_id
		ORDER BY ` + orderBy + `
		LIMIT ?`
	candidates, err := query(tx, candidateQuery, botID, at, botID, at, botUpdateClaimChatBatch)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, tx.Commit()
	}

	var job Row
	for _, candidate := range candidates {
		chatID := integer(candidate["chat_id"])
		// Lock at most the first row in each state for this chat. Reading the
		// two heads separately uses idx_bot_update_chat_order and avoids sorting
		// every active row in the chat. The transaction is short; a competing
		// worker may wait here, then re-reads the committed state before it can
		// claim a later message.
		pending, pendingErr := one(tx, `SELECT * FROM ts_bot_update_queue
			WHERE bot_id=? AND chat_id=? AND state='pending'
			ORDER BY update_id ASC LIMIT 1 FOR UPDATE`, botID, chatID)
		if pendingErr != nil {
			return nil, pendingErr
		}
		running, runningErr := one(tx, `SELECT * FROM ts_bot_update_queue
			WHERE bot_id=? AND chat_id=? AND state='running'
			ORDER BY update_id ASC LIMIT 1 FOR UPDATE`, botID, chatID)
		if runningErr != nil {
			return nil, runningErr
		}

		// The oldest active update is the only one allowed to run. In
		// particular, a delayed retry or a live lease still blocks later
		// messages from the same chat.
		if pending != nil && (running == nil || integer(pending["update_id"]) < integer(running["update_id"])) {
			if integer(pending["not_before"]) > at {
				continue
			}
			job = pending
			break
		}
		if running != nil && integer(running["lease_until"]) <= at {
			job = running
			break
		}
	}
	if job == nil {
		return nil, tx.Commit()
	}
	attempts := integer(job["attempts"])
	if attempts >= botUpdateMaxAttempts {
		if _, err = tx.ExecContext(ctx, `UPDATE ts_bot_update_queue
			SET state='dead',lease_until=0,lease_token='',last_error=IF(last_error='','重试次数已达上限',last_error),updated_at=?
			WHERE id=?`, now(), job["id"]); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	token := randomHex(16)
	until := at + botUpdateLease.Milliseconds()
	if _, err = tx.ExecContext(ctx, `UPDATE ts_bot_update_queue
		SET state='running',attempts=attempts+1,lease_until=?,lease_token=?,updated_at=? WHERE id=?`,
		until, token, now(), job["id"]); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return catalogMerge(job, Row{
		"state": "running", "attempts": attempts + 1,
		"lease_until": until, "lease_token": token,
	}), nil
}

func botUpdateRetryDelay(attempt int64, err error) time.Duration {
	delay := min(time.Duration(30*time.Second), time.Duration(500*time.Millisecond)<<min(int64(6), max(int64(0), attempt-1)))
	var telegram *TelegramError
	if errors.As(err, &telegram) && telegram.RetryAfter > 0 {
		delay = max(delay, time.Duration(telegram.RetryAfter)*time.Second)
	}
	return delay
}

func botUpdateRetryable(err error) bool {
	if err == nil {
		return false
	}
	var domain *DomainError
	if errors.As(err, &domain) && domain.Status >= 400 && domain.Status < 500 {
		return false
	}
	var telegram *TelegramError
	if errors.As(err, &telegram) && telegram.Code >= 400 && telegram.Code < 500 && telegram.Code != 429 {
		return false
	}
	return true
}

func (a *App) finishBotUpdate(ctx context.Context, job Row, err error) error {
	state := "done"
	delay := int64(0)
	lastError := ""
	at := time.Now().UnixMilli()
	if err != nil {
		lastError = clip(err.Error(), 500)
		if botUpdateRetryable(err) && integer(job["attempts"]) < botUpdateMaxAttempts {
			state = "pending"
			delay = botUpdateRetryDelay(integer(job["attempts"]), err).Milliseconds()
		} else if botUpdateRetryable(err) {
			state = "dead"
		} else {
			state = "done"
		}
	}
	var completed any
	if state == "done" || state == "dead" {
		completed = now()
	}
	result, dbErr := a.DB.ExecContext(ctx, `UPDATE ts_bot_update_queue
		SET state=?,not_before=?,lease_until=0,lease_token='',last_error=?,completed_at=?,updated_at=?
		WHERE id=? AND state='running' AND lease_token=?`,
		state, at+delay, lastError, completed, now(), job["id"], job["lease_token"])
	if dbErr != nil {
		return dbErr
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return errors.New("Telegram update lease was lost before finalization")
	}
	return nil
}

func (a *App) renewBotUpdateLease(ctx context.Context, cancel context.CancelFunc, job Row) error {
	ticker := time.NewTicker(botUpdateLease / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			result, err := a.DB.ExecContext(ctx, `UPDATE ts_bot_update_queue SET lease_until=?,updated_at=?
				WHERE id=? AND state='running' AND lease_token=?`,
				time.Now().Add(botUpdateLease).UnixMilli(), now(), job["id"], job["lease_token"])
			if err != nil {
				cancel()
				return fmt.Errorf("renew Telegram update lease: %w", err)
			}
			affected, err := result.RowsAffected()
			if err != nil {
				cancel()
				return fmt.Errorf("check Telegram update lease: %w", err)
			}
			if affected != 1 {
				cancel()
				return errors.New("Telegram update lease was lost")
			}
		}
	}
}

func (a *App) processBotUpdateJob(ctx context.Context, job Row) error {
	current, err := a.botCredentials()
	if err != nil {
		return err
	}
	snapshot := decode(str(job["bot_payload"]))
	if str(current["version"]) != str(job["credential_version"]) ||
		botCredentialID(current) != integer(job["bot_id"]) ||
		integer(snapshot["id"]) != integer(job["bot_id"]) {
		// Credentials are intentionally never transferred across bots. The
		// worker treats this sentinel as terminal without executing an action.
		return errBotUpdateStaleCredential
	}
	ctx = withBotUpdateCredential(ctx, current)
	update := decode(str(job["update_payload"]))
	return a.processBotUpdate(ctx, update, snapshot)
}

func (a *App) runBotUpdateWorker(ctx context.Context, botID int64, worker int) {
	defer func() {
		a.setWorkerState("bot_update_queue", Row{"worker_" + fmt.Sprint(worker): "stopped", "heartbeat": time.Now().Unix()})
	}()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	prioritizeLatest := worker < botUpdatePriorityWorkerCount
	for ctx.Err() == nil {
		job, err := a.claimBotUpdate(ctx, botID, prioritizeLatest)
		if err != nil {
			if !waitContext(ctx, time.Second) {
				return
			}
			continue
		}
		if job == nil {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			continue
		}
		jobCtx, cancel := context.WithCancel(ctx)
		renewDone := make(chan error, 1)
		go func() {
			renewDone <- a.renewBotUpdateLease(jobCtx, cancel, job)
		}()
		err = a.processBotUpdateJobSafely(jobCtx, job)
		cancel()
		renewErr := <-renewDone
		if renewErr != nil && !errors.Is(renewErr, context.Canceled) {
			err = renewErr
		}
		if errors.Is(err, errBotUpdateStaleCredential) {
			err = nil
		}
		if finishErr := a.finishBotUpdate(ctx, job, err); finishErr != nil && !errors.Is(finishErr, context.Canceled) {
			log.Printf("Bot update queue worker %d could not finalize a job (%T)", worker, finishErr)
		}
		a.setWorkerState("bot_update_queue", Row{"worker_" + fmt.Sprint(worker): "running", "heartbeat": time.Now().Unix()})
	}
}

func (a *App) processBotUpdateJobSafely(ctx context.Context, job Row) (err error) {
	return runBotUpdateSafely(func() error {
		return a.processBotUpdateJob(ctx, job)
	})
}

func runBotUpdateSafely(process func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			// Panics are isolated to the current update. Do not include the
			// panic value in logs or queue state; it may contain user content.
			err = errors.New("panic while processing Telegram update")
		}
	}()
	return process()
}

var errBotUpdateStaleCredential = errors.New("Bot credential changed")

func (a *App) RunBotUpdateQueue(ctx context.Context) {
	var botID int64
	var stopWorkers context.CancelFunc
	var workers sync.WaitGroup
	switchBot := func(nextBotID int64) {
		if nextBotID == botID {
			return
		}
		if stopWorkers != nil {
			stopWorkers()
			workers.Wait()
			stopWorkers = nil
		}
		botID = nextBotID
		if botID <= 0 {
			return
		}
		workerCtx, cancel := context.WithCancel(ctx)
		stopWorkers = cancel
		for worker := 0; worker < botUpdateWorkerCount; worker++ {
			workers.Add(1)
			go func(worker int) {
				defer workers.Done()
				a.runBotUpdateWorker(workerCtx, botID, worker)
			}(worker)
		}
	}
	reconcile := func() {
		credential, err := a.botCredentials()
		if err != nil {
			return
		}
		switchBot(botCredentialID(credential))
	}
	reconcile()
	ticker := time.NewTicker(time.Second)
	retention := time.NewTicker(time.Hour)
	defer ticker.Stop()
	defer retention.Stop()
	for {
		select {
		case <-ctx.Done():
			if stopWorkers != nil {
				stopWorkers()
				workers.Wait()
			}
			return
		case <-retention.C:
			a.cleanupBotUpdateQueue(ctx)
		case <-ticker.C:
			reconcile()
		}
	}
}

func (a *App) cleanupBotUpdateQueue(ctx context.Context) {
	_ = a.cleanupBotSubmissionBatches(ctx)
	cutoff := time.Now().In(location).Add(-30 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	for i := 0; i < 5; i++ {
		result, err := a.DB.ExecContext(ctx, `DELETE FROM ts_bot_update_queue
			WHERE state IN('done','dead') AND completed_at IS NOT NULL AND completed_at<?
			ORDER BY id LIMIT 1000`, cutoff)
		if err != nil {
			return
		}
		rows, err := result.RowsAffected()
		if err != nil || rows < 1000 {
			return
		}
	}
}
