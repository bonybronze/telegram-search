package app

import (
	"context"
	"errors"
	"strings"
)

// Telegram returns the original text when replying to a pre-upgrade prompt.
const botAddPromptLegacyText = "提交 Telegram 资源\n\n请直接回复这条消息，只发一个 @用户名、t.me 公开链接或完整的私人邀请链接，不用再输入 /add。\n\n审核通过后，链接可能出现在公开搜索中；请仅提交你有权分享的邀请。"
const botAddPromptIntro = "提交 Telegram 资源\n\n请直接回复这条消息，每行一个链接，一次最多 20 条，不用再输入 /add。\n支持 @用户名、http/https 的 t.me 公开链接或完整的私人邀请链接，可以混合提交。\n\n"
const botAddPromptNotice = "系统会逐条识别、去重并返回汇总。私人邀请链接免审收录，可在公开搜索中展示。请仅提交你有权公开分享的邀请。"
const botAddPromptText = botAddPromptIntro + "示例（任选一种）：\n@WST178\nhttps://t.me/WST178\n\n" + botAddPromptNotice

// Old Telegram messages retain their original examples when quoted.
const botAddLegacyIntro = botAddPromptIntro + "示例：\n@idc118\nhttps://t.me/example_channel\n\n"
const botAddPromptLegacyBatchText = botAddLegacyIntro + "系统逐条识别、去重并返回汇总；审核通过后，链接可能出现在公开搜索中。请仅提交你有权分享的邀请。"
const botAddPromptPreviousText = botAddLegacyIntro + botAddPromptNotice

func (a *App) botAddPrompt(ctx context.Context, chatID int64) error {
	return a.botPanelText(ctx, chatID, botAddPromptText, Row{
		"reply_markup": Row{"force_reply": true, "input_field_placeholder": "每行一个，如 @WST178 或 https://t.me/WST178"},
	})
}

// Only native replies to the bot's current /add panel start a submission.
// Unquoted text and replies to other messages keep their normal handlers.
func (a *App) botAddReply(ctx context.Context, m Row, botID, chatID int64, text string) (bool, error) {
	prompt := object(m["reply_to_message"])
	promptID := integer(prompt["message_id"])
	author := object(prompt["from"])
	if promptID <= 0 || botID <= 0 || integer(author["id"]) != botID || !boolean(author["is_bot"]) {
		return false, nil
	}
	switch str(prompt["text"]) {
	case botAddPromptText, botAddPromptPreviousText, botAddPromptLegacyText, botAddPromptLegacyBatchText:
	default:
		return false, nil
	}
	panel, err := one(a.DB, "SELECT message_id FROM ts_bot_chat_views WHERE bot_id=? AND chat_id=? AND view_key='panel'", botID, chatID)
	if err != nil {
		return true, err
	}
	if integer(panel["message_id"]) != promptID {
		// A summary delivery failure may replay a batch after its prompt was
		// retired. Only this exact, previously registered input can resume.
		started, err := a.botSubmissionBatchStarted(ctx, botID, chatID, integer(m["message_id"]))
		if err != nil {
			return true, err
		}
		if started {
			return true, a.botSubmitInput(ctx, m, botID, chatID, text)
		}
		// An old invite reply must not fall through to search or wallet input.
		return true, catalogErr(409, "这条收录提示已失效，请重新发送 /add 后回复新提示。")
	}
	if text == "" {
		return true, catalogErr(422, "请回复收录提示，每行发送一个 @用户名 或 Telegram 链接。")
	}
	return true, a.botSubmitInput(ctx, m, botID, chatID, text)
}

func (a *App) botSubmitLink(ctx context.Context, m Row, botID, chatID int64, link string) error {
	user, err := a.telegramUser(object(m["from"]))
	if err != nil {
		return err
	}
	row, err := a.submitTelegram(ctx, integer(user["id"]), link)
	if err != nil {
		return err
	}
	return a.botSendSubmissionReceipt(ctx, m, botID, chatID, row)
}

func (a *App) botSendSubmissionReceipt(ctx context.Context, m Row, botID, chatID int64, row Row) error {
	_, invite := telegramInviteURL(str(row["url"]))
	params := catalogMerge(replyContext(m), Row{"parse_mode": "HTML"})
	if invite {
		// Hide a quoted invitation, while keeping a forum group's topic.
		delete(params, "reply_parameters")
	}
	icons := iconCatalog(a.Root)
	receipt := botSubmissionReceipt(row, invite, icons, true)
	send := func(text string) error {
		if chatID < 0 {
			text = strings.Replace(text, "在「我的 → 我的提交记录」", "私聊机器人，在「我的 → 我的提交记录」", 1)
			return a.sendGroupPanelMessage(ctx, botID, catalogMerge(params, Row{
				"chat_id": chatID, "text": text, "link_preview_options": Row{"is_disabled": true},
			}))
		}
		return a.botRecordText(ctx, botID, chatID, text, params)
	}
	err := send(receipt)
	var te *TelegramError
	if errors.As(err, &te) && te.Code == 400 && strings.Contains(receipt, "<tg-emoji ") {
		reason := strings.ToLower(te.Description)
		if strings.Contains(reason, "emoji") || strings.Contains(reason, "parse entities") {
			// Telegram rejected the message before delivery. Keep the same
			// receipt and typography, using the icon pack's fallback emoji.
			return send(botSubmissionReceipt(row, invite, icons, false))
		}
	}
	return err
}

func botSubmissionReceipt(row Row, invite bool, icons Row, custom bool) string {
	line := func(icon, text string) string {
		entry := object(icons[icon])
		symbol := escape(entry["emoji"])
		if custom && symbol != "" {
			if tag := telegramIconHTML(entry); tag != "" {
				symbol = tag
			}
		}
		if symbol == "" {
			return text
		}
		return symbol + " " + text
	}
	kind := str(row["type"])
	typeLabel := str(ResourceTypes[kind])
	if typeLabel == "" {
		kind, typeLabel = "other", "其他"
	}
	if object(icons[kind])["emoji"] == nil {
		kind = "file"
	}
	title := strings.Join(strings.Fields(str(row["title"])), " ")
	if title == "" {
		title = "未命名资源"
	}
	link := "—"
	if invite {
		title = botSubmissionInviteRedactor(str(row["url"])).Replace(title)
		link = "私人邀请链接（已隐藏）"
	} else if url := escape(row["url"]); url != "" {
		link = `<a href="` + url + `">` + url + `</a>`
	}
	statusIcon, status, recordHint := "clock", "<b>待审核</b>", "查看进度"
	if str(row["status"]) == "approved" {
		statusIcon, status, recordHint = "check", "<b>已收录</b>（自动审核通过）", "查看详情"
		if invite {
			status = "<b>已收录</b>（私人邀请免审）"
		}
	}
	lines := []string{
		line("submit", "<b>收录申请</b> <code>#"+escape(row["id"])+"</code>"),
		"",
		line("edit", "标题：<b>"+escape(title)+"</b>"),
		line("link", "链接："+link),
		line(kind, "类型："+escape(typeLabel)),
		line(statusIcon, "状态："+status),
		"",
		line("file", "在「我的 → 我的提交记录」"+recordHint+"。"),
	}
	if invite {
		disclosure := "邀请链接可出现在公开搜索中。"
		if str(row["status"]) != "approved" {
			disclosure = "审核通过后，" + disclosure
		}
		lines = append(lines, disclosure)
	}
	return strings.Join(lines, "\n")
}

func botSubmissionInviteRedactor(raw string) *strings.Replacer {
	invite, ok := telegramInviteURL(raw)
	if !ok {
		return strings.NewReplacer()
	}
	const label = "私人邀请链接"
	code := strings.TrimPrefix(invite, "https://t.me/+")
	return strings.NewReplacer(raw, label, invite, label, code, "[邀请码已隐藏]")
}
