package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	botUpdateClaimChatBatch = 64
	botUpdateWorkerCount    = 8
	botUpdateClaimTimeout   = 2 * time.Second
	botUpdatePollInterval   = 150 * time.Millisecond
	botUpdateLease          = 2 * time.Minute
	botUpdateMaxAttempts    = int64(5)
	botUpdateSettleDelay    = 250 * time.Millisecond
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

// Discover only runnable chats, not arbitrary due followers. Aggregate active
// rows first; a live lease or a delayed first message must disqualify a chat
// BEFORE LIMIT. The unique lookup here uses BOTH columns, never an ordered
// scan of the bot's entire update history.
func (a *App) botUpdateCandidates(ctx context.Context, botID int64, latest bool) ([]int64, error) {
	at := time.Now().UnixMilli()
	orderBy := "q.update_id ASC"
	if latest {
		orderBy = "heads.latest_id DESC"
	}
	rows, err := a.DB.QueryContext(ctx, `SELECT heads.chat_id FROM (
			SELECT chat_id, MAX(id) AS latest_id,
				COALESCE(MIN(IF(state='running',update_id,NULL)),MIN(update_id)) AS head_update
			FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending_order)
			WHERE bot_id=? AND state IN ('pending','running')
			GROUP BY chat_id
		) AS heads
		STRAIGHT_JOIN ts_bot_update_queue AS q FORCE INDEX (uq_bot_update)
			ON q.bot_id=? AND q.update_id=heads.head_update
		WHERE (q.state='pending' AND q.not_before<=?) OR (q.state='running' AND q.lease_until<=?)
		ORDER BY `+orderBy+` LIMIT ?`, botID, botID, at, at, botUpdateClaimChatBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (a *App) claimBotUpdate(ctx context.Context, botID int64, prioritizeLatest ...bool) (Row, error) {
	if botID <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, botUpdateClaimTimeout)
	defer cancel()
	chats, err := a.botUpdateCandidates(ctx, botID, len(prioritizeLatest) > 0 && prioritizeLatest[0])
	if err != nil {
		return nil, err
	}
	for _, chatID := range chats {
		job, err := a.claimBotChat(ctx, botID, chatID)
		if err != nil || job != nil {
			return job, err
		}
	}
	return nil, nil
}

// Lock one conversation per short transaction. NOWAIT applies to the head,
// not its successors: SKIP LOCKED on an ordered range could reorder messages.
func (a *App) claimBotChat(ctx context.Context, botID, chatID int64) (Row, error) {
	ctx, cancel := context.WithTimeout(ctx, botUpdateClaimTimeout)
	defer cancel()
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Anchor competing claimers to the first arrival even if a lower Telegram
	// update_id is inserted while the transaction is in flight.
	var anchor, id int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_chat)
		WHERE bot_id=? AND chat_id=? AND state='pending' ORDER BY id LIMIT 1 FOR UPDATE NOWAIT`, botID, chatID).Scan(&anchor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, botQueueLockError(err)
	}
	err = tx.QueryRowContext(ctx, `SELECT id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_chat_order)
		WHERE bot_id=? AND chat_id=? AND state='running' ORDER BY update_id LIMIT 1 FOR UPDATE NOWAIT`, botID, chatID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if anchor == 0 {
			return nil, nil
		}
		err = tx.QueryRowContext(ctx, `SELECT id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_chat_order)
			WHERE bot_id=? AND chat_id=? AND state='pending' ORDER BY update_id LIMIT 1 FOR UPDATE NOWAIT`, botID, chatID).Scan(&id)
	}
	if err != nil {
		return nil, botQueueLockError(err)
	}
	var updateID, attempts, notBefore, leaseUntil int64
	var version, botPayload, updatePayload, state string
	err = tx.QueryRowContext(ctx, `SELECT update_id,credential_version,bot_payload,update_payload,state,attempts,not_before,lease_until
		FROM ts_bot_update_queue WHERE id=? FOR UPDATE NOWAIT`, id).
		Scan(&updateID, &version, &botPayload, &updatePayload, &state, &attempts, &notBefore, &leaseUntil)
	if err != nil {
		return nil, botQueueLockError(err)
	}
	at := time.Now().UnixMilli()
	if !(state == "pending" && notBefore <= at || state == "running" && leaseUntil <= at) {
		return nil, nil
	}
	if attempts >= botUpdateMaxAttempts {
		if _, err = tx.ExecContext(ctx, `UPDATE ts_bot_update_queue
			SET state='dead',lease_until=0,lease_token='',last_error=IF(last_error='','重试次数已达上限',last_error),completed_at=?,updated_at=?
			WHERE id=?`, now(), now(), id); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	token := randomHex(16)
	until := at + botUpdateLease.Milliseconds()
	if _, err = tx.ExecContext(ctx, `UPDATE ts_bot_update_queue
		SET state='running',attempts=attempts+1,lease_until=?,lease_token=?,updated_at=? WHERE id=?`,
		until, token, now(), id); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return Row{
		"id": id, "bot_id": botID, "chat_id": chatID, "update_id": updateID,
		"credential_version": version, "bot_payload": botPayload, "update_payload": updatePayload,
		"state": "running", "attempts": attempts + 1,
		"lease_until": until, "lease_token": token,
	}, nil
}

func botQueueLockError(err error) error {
	var dbErr *mysql.MySQLError
	if errors.Is(err, sql.ErrNoRows) || errors.As(err, &dbErr) && dbErr.Number == 3572 { // ER_LOCK_NOWAIT
		return nil
	}
	return err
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

type botChatResult struct {
	chatID int64
	more   bool
}

// Keep discovery off the workers' completion path: even a slow range read
// must not pause a chat that has already been admitted to the ready queue.
func (a *App) discoverBotChats(ctx context.Context, botID int64, batches chan<- []int64) {
	var lastLog time.Time
	latest := true
	for ctx.Err() == nil {
		scanCtx, cancel := context.WithTimeout(ctx, botUpdateClaimTimeout)
		chats, err := a.botUpdateCandidates(scanCtx, botID, latest)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			a.recordBotQueueClaimError()
			if time.Since(lastLog) >= time.Minute {
				log.Printf("Bot queue discovery failed (%T)", err)
				lastLog = time.Now()
			}
			if !waitContext(ctx, time.Second) {
				return
			}
			continue
		}
		select {
		case batches <- chats:
		case <-ctx.Done():
			return
		}
		latest = !latest
		if !waitContext(ctx, botUpdatePollInterval) {
			return
		}
	}
}

// There is only one discovery loop per bot. Its in-memory hints are disposable:
// a worker takes a durable lease only when free, and MySQL remains authoritative
// after a restart, a failed attempt or a lost hint.
func (a *App) dispatchBotUpdates(ctx context.Context, botID int64) {
	work := make(chan int64)
	done := make(chan botChatResult, botUpdateWorkerCount)
	batches := make(chan []int64)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		a.discoverBotChats(ctx, botID, batches)
	}()
	for i := 0; i < botUpdateWorkerCount; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for chatID := range work {
				more := a.runBotChatTurn(ctx, botID, chatID)
				select {
				case done <- botChatResult{chatID, more}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	defer workers.Wait()
	defer close(work)
	active := make(map[int64]bool)
	var ready []int64
	for ctx.Err() == nil {
		receive := batches
		if len(ready) >= botUpdateClaimChatBatch {
			receive = nil
		}
		var send chan int64
		var next int64
		if len(ready) > 0 {
			send, next = work, ready[0]
		}
		select {
		case <-ctx.Done():
			return
		case chats := <-receive:
			for _, chatID := range chats {
				if !active[chatID] {
					active[chatID] = true
					ready = append(ready, chatID)
				}
			}
		case send <- next:
			ready = ready[1:]
		case result := <-done:
			if result.more && len(ready) < botUpdateWorkerCount {
				// A hot chat can drain continuously without another global scan.
				ready = append(ready, result.chatID)
			} else {
				delete(active, result.chatID)
			}
		}
	}
}

func (a *App) runBotChatTurn(ctx context.Context, botID, chatID int64) bool {
	job, err := a.claimBotChat(ctx, botID, chatID)
	if err != nil {
		if ctx.Err() == nil {
			a.recordBotQueueClaimError()
		}
		return false
	}
	if job == nil {
		return false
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
	finishErr := a.finishBotUpdate(ctx, job, err)
	a.recordBotQueueResult(err, finishErr)
	return finishErr == nil && err == nil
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
		workers.Add(2)
		go func() {
			defer workers.Done()
			a.dispatchBotUpdates(workerCtx, nextBotID)
		}()
		go func() {
			defer workers.Done()
			a.runBotQueueMonitor(workerCtx, nextBotID)
		}()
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
