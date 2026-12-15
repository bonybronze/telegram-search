package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const botSubmissionBatchLimit = 20

var botBatchInviteText = regexp.MustCompile(`(?i)(?:https?://)?(?:www\.)?(?:t\.me|telegram\.me)/(?:\+|joinchat/)[A-Za-z0-9_-]+|tg://join\?invite=[A-Za-z0-9_-]+`)

type botSubmissionItemKey struct{}
type botSubmissionItem struct {
	bot, chat, message, user int64
	line                     int
	inputHash                string
}

func botSubmissionLines(text string) ([]string, error) {
	lines := []string{}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 || len(lines) > botSubmissionBatchLimit {
		return nil, catalogErr(422, fmt.Sprintf("请每行发送一个 Telegram 链接，每次 1–%d 条；本条消息未进行收录，请拆分后重试。", botSubmissionBatchLimit))
	}
	return lines, nil
}

func (a *App) botSubmitInput(ctx context.Context, m Row, botID, chatID int64, text string) error {
	lines, err := botSubmissionLines(text)
	if err != nil {
		return err
	}
	if len(lines) == 1 {
		link, _, _ := strings.Cut(lines[0], "|") // Legacy title/type syntax.
		return a.botSubmitLink(ctx, m, botID, chatID, link)
	}
	chat, from := object(m["chat"]), object(m["from"])
	if botID <= 0 || chatID <= 0 || integer(chat["id"]) != chatID ||
		str(chat["type"]) != "private" || integer(from["id"]) != chatID ||
		boolean(from["is_bot"]) || integer(m["message_id"]) <= 0 {
		return catalogErr(403, "请在自己的私聊中批量提交收录。")
	}
	user, err := a.telegramUser(from)
	if err != nil {
		return err
	}
	if !boolean(user["submission_allowed"]) {
		return catalogErr(403, "你已被禁止提交收录。 "+str(user["submission_note"]))
	}
	if str(a.Settings()["submissions_enabled"]) != "1" {
		return catalogErr(403, "暂未开放资源提交，请稍后再来。")
	}
	key := botSubmissionItem{bot: botID, chat: chatID, message: integer(m["message_id"]), user: integer(user["id"])}
	results := make([]Row, 0, len(lines))
	seen := map[string]int{}
	private := false
	for i, raw := range lines {
		if err := ctx.Err(); err != nil {
			return err // The persistent Telegram queue resumes unfinished items.
		}
		key.line, key.inputHash = i+1, hash(raw)
		link, _, _ := strings.Cut(raw, "|")
		canonical, invalid := NormalizeResourceURL(link, "other")
		_, invite := telegramInviteURL(link)
		private = private || invite || strings.Contains(link, "/+") ||
			strings.Contains(strings.ToLower(link), "joinchat/") || strings.HasPrefix(strings.ToLower(link), "tg://join")
		cached, err := a.botSubmissionItem(ctx, key)
		if err != nil {
			return err
		}
		if cached != nil {
			results = append(results, cached)
			if invalid == nil && seen[canonical] == 0 {
				seen[canonical] = i + 1
			}
			continue
		}
		var result Row
		switch {
		case invalid != nil:
			result = Row{"outcome": "failed", "reason": "格式无效，请每行只发一个 Telegram 链接或 @用户名。"}
		case seen[canonical] > 0:
			result = Row{"outcome": "duplicate", "reason": fmt.Sprintf("与第 %d 项链接重复，已跳过。", seen[canonical])}
		default:
			seen[canonical] = i + 1
			itemCtx := context.WithValue(ctx, botSubmissionItemKey{}, key)
			row, err := a.submitTelegram(itemCtx, key.user, canonical)
			if err == nil {
				// The success checkpoint is committed atomically with the
				// submission, so a restart cannot change it into "already exists".
				results = append(results, botSubmissionItemResult(row))
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var de *DomainError
			if !errors.As(err, &de) {
				return err // Database/unknown faults remain retryable queue jobs.
			}
			outcome := "failed"
			if de.Status == 409 {
				outcome = "existing"
			}
			reason := de.Message
			if invite {
				inviteURL, _ := telegramInviteURL(link)
				code := strings.TrimPrefix(inviteURL, "https://t.me/+")
				reason = strings.ReplaceAll(reason, code, "[私人邀请已隐藏]")
			}
			result = Row{"outcome": outcome, "reason": botBatchDisplayText(reason, 80)}
		}
		if err = saveBotSubmissionItem(ctx, a.DB, key, result); err != nil {
			return err
		}
		results = append(results, result)
	}
	params := catalogMerge(replyContext(m), Row{"parse_mode": "HTML"})
	if private {
		delete(params, "reply_parameters")
	}
	icons := iconCatalog(a.Root)
	text = botSubmissionBatchReceipt(results, icons, true)
	send := func(text string) error {
		_, err := a.deliverBotView(ctx, botID, chatID, fmt.Sprintf("add-batch:%d", key.message), 0, catalogMerge(params, Row{
			"text": text, "link_preview_options": Row{"is_disabled": true},
		}))
		return err
	}
	err = send(text)
	var te *TelegramError
	if errors.As(err, &te) && te.Code == 400 && strings.Contains(text, "<tg-emoji ") &&
		(strings.Contains(strings.ToLower(te.Description), "emoji") || strings.Contains(strings.ToLower(te.Description), "parse entities")) {
		return send(botSubmissionBatchReceipt(results, icons, false))
	}
	return err
}

func (a *App) botSubmissionBatchStarted(ctx context.Context, bot, chat, message int64) (bool, error) {
	var count int
	err := a.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ts_bot_submission_batch_items
		WHERE bot_id=? AND chat_id=? AND message_id=?`, bot, chat, message).Scan(&count)
	return count > 0, err
}

func (a *App) botSubmissionItem(ctx context.Context, item botSubmissionItem) (Row, error) {
	if _, err := a.DB.ExecContext(ctx, `INSERT IGNORE INTO ts_bot_submission_batch_items
		(bot_id,chat_id,message_id,line_no,input_hash,user_id,state,result,created_at,updated_at)
		VALUES(?,?,?,?,?,?,'pending','{}',?,?)`,
		item.bot, item.chat, item.message, item.line, item.inputHash, item.user, now(), now()); err != nil {
		return nil, err
	}
	var inputHash, state, payload string
	var user int64
	if err := a.DB.QueryRowContext(ctx, `SELECT input_hash,user_id,state,result FROM ts_bot_submission_batch_items
		WHERE bot_id=? AND chat_id=? AND message_id=? AND line_no=?`,
		item.bot, item.chat, item.message, item.line).Scan(&inputHash, &user, &state, &payload); err != nil {
		return nil, err
	}
	if inputHash != item.inputHash || user != item.user {
		return nil, catalogErr(409, "这条批量提交消息的内容已变更，请发送新消息重试。")
	}
	if state == "done" {
		result := decode(payload)
		if str(result["outcome"]) == "" {
			return nil, errors.New("invalid persisted batch submission result")
		}
		return result, nil
	}
	return nil, nil
}

type botSubmissionExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveBotSubmissionItem(ctx context.Context, db botSubmissionExecutor, item botSubmissionItem, result Row) error {
	res, err := db.ExecContext(ctx, `UPDATE ts_bot_submission_batch_items SET state='done',result=?,updated_at=?
		WHERE bot_id=? AND chat_id=? AND message_id=? AND line_no=? AND input_hash=? AND user_id=? AND state='pending'`,
		encode(result), now(), item.bot, item.chat, item.message, item.line, item.inputHash, item.user)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return errors.New("batch submission checkpoint was changed")
	}
	return err
}

func completeBotSubmissionItem(ctx context.Context, tx *sql.Tx, row Row) error {
	item, ok := ctx.Value(botSubmissionItemKey{}).(botSubmissionItem)
	if !ok {
		return nil
	}
	return saveBotSubmissionItem(ctx, tx, item, botSubmissionItemResult(row))
}

func botSubmissionItemResult(row Row) Row {
	title := botBatchDisplayText(str(row["title"]), 32)
	if _, private := telegramInviteURL(str(row["url"])); private {
		title = "私人邀请（链接已隐藏）"
	}
	return Row{"outcome": str(row["status"]), "id": row["id"],
		"title": title, "type": row["type"]}
}

func botBatchDisplayText(text string, limit int) string {
	text = botBatchInviteText.ReplaceAllString(text, "[私人邀请已隐藏]")
	return clip(strings.Join(strings.Fields(text), " "), limit)
}

func botSubmissionBatchReceipt(results []Row, icons Row, custom bool) string {
	symbol := func(key string) string {
		icon := object(icons[key])
		if custom {
			if html := telegramIconHTML(icon); html != "" {
				return html + " "
			}
		}
		if s := str(icon["emoji"]); s != "" {
			return escape(s) + " "
		}
		return ""
	}
	counts := map[string]int{}
	lines := []string{}
	for i, result := range results {
		outcome := str(result["outcome"])
		counts[outcome]++
		icon, label := "close", "失败"
		switch outcome {
		case "approved":
			icon, label = "check", "已收录"
		case "pending":
			icon, label = "clock", "待审核"
		case "existing":
			icon, label = "file", "已存在"
		case "duplicate":
			icon, label = "file", "重复"
		}
		detail := str(result["reason"])
		if outcome == "approved" || outcome == "pending" {
			detail = fmt.Sprintf("#%s · %s", str(result["id"]), str(result["title"]))
		}
		lines = append(lines, fmt.Sprintf("%d. %s<b>%s</b> · %s", i+1, symbol(icon), label, escape(detail)))
	}
	header := fmt.Sprintf("%s<b>批量收录结果</b>\n\n共 %d 项 · 已收录 %d · 待审核 %d\n已存在 %d · 重复 %d · 失败 %d",
		symbol("submit"), len(results), counts["approved"], counts["pending"], counts["existing"], counts["duplicate"], counts["failed"])
	return header + "\n\n" + strings.Join(lines, "\n") + "\n\n在「我的 → 我的提交记录」查看进度。\n私人邀请链接不会在回执中显示。"
}

// Matches the source Telegram queue's bounded retention. Retain checkpoints
// while a queued update in this chat could still resume interrupted work.
func (a *App) cleanupBotSubmissionBatches(ctx context.Context) error {
	_, err := a.DB.ExecContext(ctx, `DELETE FROM ts_bot_submission_batch_items
		WHERE state='done' AND created_at<? AND NOT EXISTS (
			SELECT 1 FROM ts_bot_update_queue q
			WHERE q.bot_id=ts_bot_submission_batch_items.bot_id
				AND q.chat_id=ts_bot_submission_batch_items.chat_id AND q.state IN('pending','running')
		) LIMIT 2000`, future(-30*24*time.Hour))
	return err
}
