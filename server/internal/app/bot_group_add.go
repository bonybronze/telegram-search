package app

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// In groups /add always refers to this chat. Arbitrary links and the private
// submission prompt remain private-chat features.
func (a *App) botAddCurrentGroup(ctx context.Context, message Row, botID int64, argument string) error {
	chat, from := object(message["chat"]), object(message["from"])
	chatID, userID := integer(chat["id"]), integer(from["id"])
	if botID <= 0 || chatID >= 0 || userID <= 0 || integer(message["message_id"]) <= 0 {
		return nil
	}
	if a.RateLimit(fmt.Sprintf("group-add:%d:%d:%d", botID, chatID, userID), 3, 60) != nil ||
		a.RateLimit(fmt.Sprintf("group-add-chat:%d:%d", botID, chatID), 12, 60) != nil {
		return nil
	}
	if _, err := a.groupPanelActor(ctx, botID, chat, from); err != nil {
		return err
	}
	if argument != "" {
		return catalogErr(422, "在群内直接发送 /add 即可收录当前群组，无需附加链接。提交其他链接请私聊机器人。")
	}
	if str(a.Settings()["submissions_enabled"]) != "1" {
		return catalogErr(403, "暂未开放资源提交，请稍后再来。")
	}
	user, err := a.telegramUser(from)
	if err != nil {
		return err
	}
	if !boolean(user["submission_allowed"]) {
		return catalogErr(403, "你已被禁止提交收录。 "+str(user["submission_note"]))
	}
	if err := a.limitCatalogSubmission(integer(user["id"])); err != nil {
		return err
	}
	// The search switch does not disable administration or submissions.
	if err := a.requireGroupSearchPermissions(ctx, botID, chat); err != nil {
		return err
	}
	metadataCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	current, err := a.telegramForBot(metadataCtx, botID, "getChat", Row{"chat_id": chatID})
	if err != nil {
		return catalogErr(502, "暂时无法读取当前群资料，请稍后重新发送 /add。")
	}
	if integer(current["id"]) != chatID || (str(current["type"]) != "group" && str(current["type"]) != "supergroup") {
		return catalogErr(422, "返回的群资料与当前群不一致，未提交收录。")
	}
	link := telegramChatMetadataURL(current)
	if link == "" {
		return catalogErr(422, "当前群没有可读取的公开链接或邀请链接。请管理员设置链接后重试，或私聊机器人提交已有的私人邀请链接。")
	}
	title := strings.TrimSpace(str(current["title"]))
	if title == "" {
		return catalogErr(422, "未能读取当前群名称，请稍后重试。")
	}
	// Return the existing review/status without making unnecessary member-count
	// requests. The write transaction repeats this check to prevent races.
	for _, table := range []string{"resources", "submissions"} {
		existing, err := one(a.DB, "SELECT * FROM ts_"+table+" WHERE url_hash=?", hash(link))
		if err != nil {
			return err
		}
		if existing != nil {
			return catalogErr(409, catalogDuplicateMessage(existing, table == "submissions"))
		}
	}
	count, err := a.telegramForBot(metadataCtx, botID, "getChatMemberCount", Row{"chat_id": chatID})
	if err != nil {
		return catalogErr(502, "暂时无法读取群人数，请稍后重新发送 /add。")
	}
	members := integer(count["ok"])
	_, invalidBoolean := count["ok"].(bool)
	if count["ok"] == nil || invalidBoolean || members <= 0 || str(count["ok"]) != fmt.Sprint(members) {
		return catalogErr(502, "未获取到有效的群人数，请稍后重试。")
	}
	if err := metadataCtx.Err(); err != nil {
		return catalogErr(502, "读取群资料超时，请稍后重试。")
	}
	row, err := a.persistCatalogSubmissionContext(ctx, integer(user["id"]), Row{
		"url": link, "type": "group", "title": clip(title, 180),
		"description": clip(strings.TrimSpace(str(current["description"])), 5000),
	}, 0, true, members)
	if err != nil {
		return err
	}
	return a.botSendSubmissionReceipt(ctx, message, botID, chatID, row)
}
