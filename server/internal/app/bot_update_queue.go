package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	botUpdateClaimChatBatch = 64
	// Candidate discovery must never GROUP BY the retained queue history. Each
	// branch reads a bounded, due-only slice from its covering index and the
	// outer grouping only deduplicates that small slice. This keeps fresh
	// messages discoverable while an old backlog is draining.
	botUpdateCandidateScanLimit = 1024
	botUpdateWorkerCount        = 8
	botUpdateClaimTimeout       = 2 * time.Second
	botUpdatePollInterval       = 150 * time.Millisecond
	botPriorityScanInterval     = time.Second
	// Emergency interaction lane: only bot-addressed group /start updates in
	// the latest bounded update-ID window, and only during a large backlog.
	botUpdatePriorityBacklog = 1000
	botUpdatePriorityScan    = 4096
	botUpdatePriorityLimit   = 64
	botUpdatePriorityBurst   = 2
	// Queue status is informational. Cap its count probes so opening the admin
	// page never scans an unbounded backlog or the retained dead-letter history.
	botQueueStatusCountLimit = 1000
	botUpdateLease           = 2 * time.Minute
	botUpdateMaxAttempts     = int64(5)
	botUpdateSettleDelay     = 250 * time.Millisecond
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
		return Row{
			"available": true,
			"pending":   int64(0), "pending_capped": false,
			"processing": int64(0), "processing_capped": false,
			"dead": int64(0), "dead_capped": false,
			"oldest_pending_seconds": int64(0),
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Each branch is an index-only range lookup over (bot_id,state,...), and
	// stops after limit+1 rows. The extra row tells the UI to show "1000+".
	// This avoids the previous SUM/MIN over every retained queue row.
	rows, err := a.DB.QueryContext(ctx, `SELECT state,id FROM (
		(SELECT 'pending' AS state,id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending)
			WHERE bot_id=? AND state='pending' LIMIT ?)
		UNION ALL
		(SELECT 'running' AS state,id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending)
			WHERE bot_id=? AND state='running' LIMIT ?)
		UNION ALL
		(SELECT 'dead' AS state,id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending)
			WHERE bot_id=? AND state='dead' LIMIT ?)
	) AS queue_sample`,
		botID, botQueueStatusCountLimit+1,
		botID, botQueueStatusCountLimit+1,
		botID, botQueueStatusCountLimit+1,
	)
	if err != nil {
		return Row{"available": false}
	}
	defer rows.Close()
	counts := map[string]int64{"pending": 0, "running": 0, "dead": 0}
	for rows.Next() {
		var state string
		var id int64
		if err := rows.Scan(&state, &id); err != nil {
			return Row{"available": false}
		}
		if _, ok := counts[state]; ok {
			counts[state]++
		}
	}
	if err := rows.Err(); err != nil {
		return Row{"available": false}
	}

	oldestPendingSeconds := int64(0)
	err = a.DB.QueryRowContext(ctx, `SELECT GREATEST(0,TIMESTAMPDIFF(SECOND,created_at,NOW()))
		FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending_age)
		WHERE bot_id=? AND state='pending'
		ORDER BY created_at ASC LIMIT 1`, botID).Scan(&oldestPendingSeconds)
	if err != nil && err != sql.ErrNoRows {
		return Row{"available": false}
	}

	return Row{
		"available":              true,
		"pending":                min(counts["pending"], int64(botQueueStatusCountLimit)),
		"pending_capped":         counts["pending"] > botQueueStatusCountLimit,
		"processing":             min(counts["running"], int64(botQueueStatusCountLimit)),
		"processing_capped":      counts["running"] > botQueueStatusCountLimit,
		"dead":                   min(counts["dead"], int64(botQueueStatusCountLimit)),
		"dead_capped":            counts["dead"] > botQueueStatusCountLimit,
		"oldest_pending_seconds": oldestPendingSeconds,
	}
}

// Discover only runnable chats, not arbitrary due followers. Aggregate active
// rows first; a live lease or a delayed first message must disqualify a chat
// BEFORE LIMIT. The unique lookup here uses BOTH columns, never an ordered
// scan of the bot's entire update history.
func (a *App) botUpdateCandidates(ctx context.Context, botID int64, latest bool) ([]int64, error) {
	at := time.Now().UnixMilli()
	orderBy := "MIN(s.update_id) ASC"
	if latest {
		orderBy = "MAX(s.update_id) DESC"
	}
	rows, err := a.DB.QueryContext(ctx, `SELECT s.chat_id
		FROM (
			(SELECT chat_id,update_id
				FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending_order)
				WHERE bot_id=? AND state='pending' AND not_before<=?
				ORDER BY update_id ASC LIMIT ?)
			UNION ALL
			(SELECT chat_id,update_id
				FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_lease_order)
				WHERE bot_id=? AND state='running' AND lease_until<=?
				ORDER BY update_id ASC LIMIT ?)
		) AS s
		GROUP BY s.chat_id
		ORDER BY `+orderBy+`
		LIMIT ?`, botID, at, botUpdateCandidateScanLimit,
		botID, at, botUpdateCandidateScanLimit, botUpdateClaimChatBatch)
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

type botPriorityStart struct {
	chatID, updateID int64
}

func (a *App) botPriorityStartCandidates(ctx context.Context, botID int64) ([]botPriorityStart, error) {
	if botID <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, botUpdateClaimTimeout)
	defer cancel()
	// Count at most threshold+1 indexed pending rows, never the full backlog.
	var pending int64
	err := a.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
		SELECT id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending)
		WHERE bot_id=? AND state='pending' LIMIT ?
	) AS backlog`, botID, botUpdatePriorityBacklog+1).Scan(&pending)
	if err != nil || pending <= botUpdatePriorityBacklog {
		return nil, err
	}
	var latestUpdate int64
	err = a.DB.QueryRowContext(ctx, `SELECT update_id FROM ts_bot_update_queue FORCE INDEX (uq_bot_update)
		WHERE bot_id=? ORDER BY update_id DESC LIMIT 1`, botID).Scan(&latestUpdate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Filter the JSON fields in MySQL before LIMIT. Fetching the newest 64 rows
	// first would let ordinary traffic hide an older /start in the same bounded
	// range. The update-ID range caps the indexed scan even when the backlog is
	// months old; queue age is intentionally not a condition here.
	rows, err := a.DB.QueryContext(ctx, `SELECT q.chat_id,q.update_id,q.bot_payload,q.update_payload
		FROM ts_bot_update_queue AS q FORCE INDEX (uq_bot_update)
		JOIN (
			SELECT chat_id,MAX(update_id) AS update_id
			FROM ts_bot_update_queue FORCE INDEX (uq_bot_update)
			WHERE bot_id=? AND update_id>? AND update_id<=? AND state='pending'
			  AND not_before<=?
			  AND JSON_UNQUOTE(JSON_EXTRACT(update_payload,'$.message.chat.type')) IN ('group','supergroup')
			  AND CAST(JSON_UNQUOTE(JSON_EXTRACT(update_payload,'$.message.chat.id')) AS SIGNED)<0
			  AND CAST(JSON_UNQUOTE(JSON_EXTRACT(update_payload,'$.message.from.id')) AS UNSIGNED)>0
			  AND (JSON_EXTRACT(update_payload,'$.message.from.is_bot') IS NULL
			       OR JSON_EXTRACT(update_payload,'$.message.from.is_bot')=false)
			  AND LOWER(JSON_UNQUOTE(JSON_EXTRACT(update_payload,'$.message.text'))) =
			      LOWER(CONCAT('/start@',JSON_UNQUOTE(JSON_EXTRACT(bot_payload,'$.username'))))
			  AND JSON_EXTRACT(update_payload,'$.message.reply_to_message') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.message.sender_chat') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.message.via_bot') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.message.forward_origin') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.message.forward_date') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.message.new_chat_members') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.message.left_chat_member') IS NULL
			  AND (JSON_EXTRACT(update_payload,'$.message.is_automatic_forward') IS NULL
			       OR JSON_EXTRACT(update_payload,'$.message.is_automatic_forward')=false)
			  AND JSON_EXTRACT(update_payload,'$.callback_query') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.edited_message') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.channel_post') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.edited_channel_post') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.my_chat_member') IS NULL
			  AND JSON_EXTRACT(update_payload,'$.chat_member') IS NULL
			GROUP BY chat_id
			ORDER BY MAX(update_id) DESC
			LIMIT ?
		) AS candidate ON candidate.chat_id=q.chat_id AND candidate.update_id=q.update_id
		WHERE q.bot_id=? AND q.state='pending'`,
		botID, latestUpdate-botUpdatePriorityScan, latestUpdate,
		time.Now().UnixMilli(), botUpdatePriorityLimit, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	priorities := make([]botPriorityStart, 0, botUpdatePriorityLimit)
	for rows.Next() {
		var chatID, updateID int64
		var botPayload, updatePayload string
		if err := rows.Scan(&chatID, &updateID, &botPayload, &updatePayload); err != nil {
			return nil, err
		}
		if !botUpdateIsGroupStart(decode(updatePayload), decode(botPayload)) {
			continue
		}
		priorities = append(priorities, botPriorityStart{chatID: chatID, updateID: updateID})
	}
	return priorities, rows.Err()
}

func botUpdateIsGroupStart(update, bot Row) bool {
	for _, key := range []string{
		"edited_message", "callback_query", "my_chat_member", "chat_member",
		"channel_post", "edited_channel_post",
	} {
		if len(object(update[key])) > 0 {
			return false
		}
	}
	message := object(update["message"])
	chat := object(message["chat"])
	from := object(message["from"])
	if message == nil || integer(chat["id"]) >= 0 ||
		!slices.Contains([]string{"group", "supergroup"}, str(chat["type"])) ||
		integer(from["id"]) <= 0 || boolean(from["is_bot"]) || len(object(message["sender_chat"])) > 0 ||
		message["reply_to_message"] != nil || message["via_bot"] != nil ||
		message["forward_origin"] != nil || message["forward_date"] != nil ||
		boolean(message["is_automatic_forward"]) || len(rowsOf(message["new_chat_members"])) > 0 ||
		len(object(message["left_chat_member"])) > 0 {
		return false
	}
	text := strings.TrimSpace(str(message["text"]))
	head, _, _ := strings.Cut(text, " ")
	if !strings.HasPrefix(head, "/") || !strings.Contains(head, "@") {
		return false
	}
	suffix := strings.SplitN(strings.TrimPrefix(head, "/"), "@", 2)
	if len(suffix) != 2 || !strings.EqualFold(suffix[0], "start") ||
		suffix[1] == "" || !strings.EqualFold(suffix[1], str(bot["username"])) {
		return false
	}
	return true
}

// claimBotPriorityStart admits only a validated start into an otherwise
// serialized group conversation. It refuses to bypass another live lease or
// any pending interaction that carries user state; older plain-text search
// messages stay queued and resume in their original order after /start.
func (a *App) claimBotPriorityStart(ctx context.Context, botID, chatID, updateID int64) (Row, error) {
	if botID <= 0 || chatID >= 0 || updateID <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, botUpdateClaimTimeout)
	defer cancel()
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Serialize with the normal claimant using the same conversation anchor.
	var anchor int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_chat)
		WHERE bot_id=? AND chat_id=? AND state='pending' ORDER BY id LIMIT 1 FOR UPDATE NOWAIT`,
		botID, chatID).Scan(&anchor)
	if err != nil {
		return nil, botQueueLockError(err)
	}
	var runningID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_chat_order)
		WHERE bot_id=? AND chat_id=? AND state='running' ORDER BY update_id LIMIT 1 FOR UPDATE NOWAIT`,
		botID, chatID).Scan(&runningID)
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, botQueueLockError(err)
	}

	var storedID, storedUpdateID, attempts, notBefore int64
	var version, botPayload, updatePayload string
	err = tx.QueryRowContext(ctx, `SELECT id,update_id,credential_version,bot_payload,update_payload,attempts,not_before
		FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_chat_order)
		WHERE bot_id=? AND chat_id=? AND update_id=? AND state='pending' AND not_before<=?
		FOR UPDATE NOWAIT`, botID, chatID, updateID, time.Now().UnixMilli()).
		Scan(&storedID, &storedUpdateID, &version, &botPayload, &updatePayload, &attempts, &notBefore)
	if err != nil {
		return nil, botQueueLockError(err)
	}
	bot, update := decode(botPayload), decode(updatePayload)
	if !botUpdateIsGroupStart(update, bot) {
		return nil, nil
	}

	// Never jump ahead of a command, callback, reply/forward, service event, or
	// non-text update. This is an indexed existence probe scoped to this chat.
	var protected int
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_chat_order)
		WHERE bot_id=? AND chat_id=? AND state='pending' AND update_id<?
		  AND (
			JSON_EXTRACT(update_payload,'$.message') IS NULL
			OR JSON_UNQUOTE(JSON_EXTRACT(update_payload,'$.message.text')) IS NULL
			OR LEFT(JSON_UNQUOTE(JSON_EXTRACT(update_payload,'$.message.text')),1)='/'
			OR JSON_EXTRACT(update_payload,'$.message.from.is_bot')=true
			OR JSON_EXTRACT(update_payload,'$.message.reply_to_message') IS NOT NULL
			OR JSON_EXTRACT(update_payload,'$.message.sender_chat') IS NOT NULL
			OR JSON_EXTRACT(update_payload,'$.message.via_bot') IS NOT NULL
			OR JSON_EXTRACT(update_payload,'$.message.forward_origin') IS NOT NULL
			OR JSON_EXTRACT(update_payload,'$.message.forward_date') IS NOT NULL
			OR JSON_EXTRACT(update_payload,'$.message.new_chat_members') IS NOT NULL
			OR JSON_EXTRACT(update_payload,'$.message.left_chat_member') IS NOT NULL
			OR JSON_EXTRACT(update_payload,'$.message.is_automatic_forward')=true
		  )
		LIMIT 1
	)`, botID, chatID, storedUpdateID).Scan(&protected)
	if err != nil || protected != 0 {
		return nil, err
	}

	// A group verification in progress is a stateful conversation even when
	// its most recent update is plain text, so keep FIFO until it is resolved.
	var challenge int
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM ts_bot_verifications
		WHERE bot_id=? AND chat_id=? AND state='pending' AND expires_at>?
		LIMIT 1
	)`, botID, chatID, now()).Scan(&challenge)
	if err != nil || challenge != 0 {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM ts_bot_join_challenges
		WHERE bot_id=? AND chat_id=? AND state IN('issuing','restricting','pending','welcoming','releasing','failing')
		  AND expires_at>?
		LIMIT 1
	)`, botID, chatID, now()).Scan(&challenge)
	if err != nil || challenge != 0 {
		return nil, err
	}

	token := randomHex(16)
	until := time.Now().Add(botUpdateLease).UnixMilli()
	if _, err = tx.ExecContext(ctx, `UPDATE ts_bot_update_queue
		SET state='running',attempts=attempts+1,lease_until=?,lease_token=?,updated_at=?
		WHERE id=? AND state='pending'`, until, token, now(), storedID); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return Row{
		"id": storedID, "bot_id": botID, "chat_id": chatID, "update_id": storedUpdateID,
		"credential_version": version, "bot_payload": botPayload, "update_payload": updatePayload,
		"state": "running", "attempts": attempts + 1,
		"lease_until": until, "lease_token": token,
	}, nil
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
	chatID     int64
	more       bool
	claimed    bool
	forceFIFO  bool
	hasPending bool
}

type botChatWork struct {
	chatID           int64
	priorityUpdateID int64
	forceFIFO        bool
}

type botDiscoveryBatch struct {
	chats      []int64
	priorities []botPriorityStart
}

// Keep discovery off the workers' completion path: even a slow range read
// must not pause a chat that has already been admitted to the ready queue.
func (a *App) discoverBotChats(ctx context.Context, botID int64, batches chan<- botDiscoveryBatch) {
	var lastLog time.Time
	var lastPriorityScan time.Time
	latest := true
	for ctx.Err() == nil {
		scanCtx, cancel := context.WithTimeout(ctx, botUpdateClaimTimeout)
		chats, err := a.botUpdateCandidates(scanCtx, botID, latest)
		if err != nil {
			cancel()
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
		var priorities []botPriorityStart
		if time.Since(lastPriorityScan) >= botPriorityScanInterval {
			priorityCtx, priorityCancel := context.WithTimeout(ctx, botUpdateClaimTimeout)
			priorities, err = a.botPriorityStartCandidates(priorityCtx, botID)
			priorityCancel()
			lastPriorityScan = time.Now()
		}
		cancel()
		if err != nil {
			a.recordBotQueueClaimError()
			if time.Since(lastLog) >= time.Minute {
				log.Printf("Bot queue priority discovery failed (%T)", err)
				lastLog = time.Now()
			}
		}
		select {
		case batches <- botDiscoveryBatch{chats: chats, priorities: priorities}:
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
	work := make(chan botChatWork)
	done := make(chan botChatResult, botUpdateWorkerCount)
	batches := make(chan botDiscoveryBatch)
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
			for item := range work {
				more, claimed, hasPending := a.runBotChatTurn(ctx, botID, item.chatID, item.priorityUpdateID, item.forceFIFO)
				select {
				case done <- botChatResult{
					chatID: item.chatID, more: more, claimed: claimed,
					forceFIFO: item.forceFIFO, hasPending: hasPending,
				}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	defer workers.Wait()
	defer close(work)
	scheduled := make(map[int64]bool)
	inFlight := make(map[int64]bool)
	var ready, priorityReady []botChatWork
	priorityBurst := 0
	priorityStreak := make(map[int64]int)
	forcedNormal := make(map[int64]bool)
	for ctx.Err() == nil {
		receive := batches
		if len(ready)+len(priorityReady) >= botUpdateClaimChatBatch {
			receive = nil
		}
		var send chan botChatWork
		var next botChatWork
		forcedIndex := -1
		for i, item := range ready {
			if forcedNormal[item.chatID] {
				forcedIndex = i
				break
			}
		}
		forcedPriorityIndex := -1
		for i, item := range priorityReady {
			if forcedNormal[item.chatID] {
				forcedPriorityIndex = i
				break
			}
		}
		sendPriority := forcedIndex < 0 && forcedPriorityIndex < 0 && len(priorityReady) > 0 &&
			(priorityBurst < botUpdatePriorityBurst || len(ready) == 0)
		sendForcedFromPriority := false
		if forcedIndex >= 0 {
			send, next = work, ready[forcedIndex]
			next.forceFIFO = true
		} else if forcedPriorityIndex >= 0 {
			send, next = work, priorityReady[forcedPriorityIndex]
			next.priorityUpdateID = 0
			next.forceFIFO = true
			sendForcedFromPriority = true
		} else if sendPriority {
			send, next = work, priorityReady[0]
		} else if len(ready) > 0 {
			send, next = work, ready[0]
		}
		select {
		case <-ctx.Done():
			return
		case batch := <-receive:
			for _, chatID := range batch.chats {
				if !scheduled[chatID] {
					scheduled[chatID] = true
					ready = append(ready, botChatWork{chatID: chatID, forceFIFO: forcedNormal[chatID]})
				}
			}
			for _, candidate := range batch.priorities {
				if !scheduled[candidate.chatID] {
					// A previously forced FIFO head may be delayed or held by
					// another worker. Wait for ordinary due-head discovery instead
					// of retrying the bypass lane on every priority scan.
					if forcedNormal[candidate.chatID] {
						continue
					}
					scheduled[candidate.chatID] = true
					priorityReady = append(priorityReady, botChatWork{
						chatID: candidate.chatID, priorityUpdateID: candidate.updateID,
					})
					continue
				}
				if inFlight[candidate.chatID] || forcedNormal[candidate.chatID] {
					continue
				}
				for i := range ready {
					if ready[i].chatID == candidate.chatID {
						ready = append(ready[:i], ready[i+1:]...)
						priorityReady = append(priorityReady, botChatWork{
							chatID: candidate.chatID, priorityUpdateID: candidate.updateID,
						})
						break
					}
				}
			}
		case send <- next:
			if sendPriority {
				priorityReady = priorityReady[1:]
				priorityBurst++
				priorityStreak[next.chatID]++
				if priorityStreak[next.chatID] >= botUpdatePriorityBurst {
					forcedNormal[next.chatID] = true
				}
			} else if sendForcedFromPriority {
				priorityReady = append(priorityReady[:forcedPriorityIndex],
					priorityReady[forcedPriorityIndex+1:]...)
				priorityBurst = 0
			} else if forcedIndex >= 0 {
				ready = append(ready[:forcedIndex], ready[forcedIndex+1:]...)
				priorityBurst = 0
			} else {
				ready = ready[1:]
				priorityBurst = 0
			}
			inFlight[next.chatID] = true
		case result := <-done:
			delete(inFlight, result.chatID)
			if result.forceFIFO && result.claimed || result.forceFIFO && !result.hasPending {
				delete(forcedNormal, result.chatID)
				delete(priorityStreak, result.chatID)
			}
			if result.more && len(ready)+len(priorityReady) < botUpdateWorkerCount {
				// A hot chat can drain continuously without another global scan.
				workItem := botChatWork{chatID: result.chatID, forceFIFO: forcedNormal[result.chatID]}
				if forcedNormal[result.chatID] {
					ready = append([]botChatWork{workItem}, ready...)
				} else {
					ready = append(ready, workItem)
				}
			} else {
				delete(scheduled, result.chatID)
			}
		}
	}
}

func (a *App) runBotChatTurn(ctx context.Context, botID, chatID, priorityUpdateID int64, forceFIFO bool) (more, claimed, hasPending bool) {
	var job Row
	var err error
	if priorityUpdateID > 0 {
		job, err = a.claimBotPriorityStart(ctx, botID, chatID, priorityUpdateID)
	} else {
		job, err = a.claimBotChat(ctx, botID, chatID)
	}
	if err != nil {
		if ctx.Err() == nil {
			a.recordBotQueueClaimError()
		}
		if forceFIFO {
			hasPending, err = a.botChatHasPending(ctx, botID, chatID)
			if err != nil {
				hasPending = true
			}
		}
		return false, false, hasPending
	}
	if job == nil {
		if forceFIFO {
			hasPending, err = a.botChatHasPending(ctx, botID, chatID)
			if err != nil {
				hasPending = true
			}
		}
		return false, false, hasPending
	}
	// A single update must not hold a queue worker forever when Telegram or
	// MySQL is degraded. The lease renewer still protects longer media/admin
	// actions, but the normal interaction path gets a hard upper bound and
	// returns the job to the durable queue for retry.
	jobCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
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
	return finishErr == nil && err == nil, true, false
}

func (a *App) botChatHasPending(ctx context.Context, botID, chatID int64) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, botUpdateClaimTimeout)
	defer cancel()
	var pending bool
	err := a.DB.QueryRowContext(probeCtx, `SELECT EXISTS(
		SELECT 1 FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_chat)
		WHERE bot_id=? AND chat_id=? AND state='pending' LIMIT 1
	)`, botID, chatID).Scan(&pending)
	return pending, err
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
			backoff := time.Second
			for workerCtx.Err() == nil {
				panicked := runRecovered("telegram update dispatcher", func() {
					a.dispatchBotUpdates(workerCtx, nextBotID)
				})
				if workerCtx.Err() != nil {
					return
				}
				if panicked {
					log.Printf("Telegram update dispatcher will restart in %s", backoff)
				} else {
					log.Printf("Telegram update dispatcher exited unexpectedly; restarting in %s", backoff)
				}
				if !supervisorBackoff(workerCtx, backoff) {
					return
				}
				if backoff < 30*time.Second {
					backoff *= 2
					if backoff > 30*time.Second {
						backoff = 30 * time.Second
					}
				}
			}
		}()
		go func() {
			defer workers.Done()
			backoff := time.Second
			for workerCtx.Err() == nil {
				panicked := runRecovered("telegram queue monitor", func() {
					a.runBotQueueMonitor(workerCtx, nextBotID)
				})
				if workerCtx.Err() != nil {
					return
				}
				if panicked {
					log.Printf("Telegram queue monitor will restart in %s", backoff)
				} else {
					log.Printf("Telegram queue monitor exited unexpectedly; restarting in %s", backoff)
				}
				if !supervisorBackoff(workerCtx, backoff) {
					return
				}
				if backoff < 30*time.Second {
					backoff *= 2
					if backoff > 30*time.Second {
						backoff = 30 * time.Second
					}
				}
			}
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
