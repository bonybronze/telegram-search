package app

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Always resolve the saved link through the active Telegram account. Neither
// the link nor the target chat ID is supplied by the callback.
func personalRefreshSnapshot(db Queryer, userID, resourceID, telegramID int64, lock bool) (Row, error) {
	q := `SELECT r.* FROM ts_resources r JOIN ts_users u ON u.id=r.owner_id
		WHERE r.id=? AND r.owner_id=? AND u.telegram_id=? AND u.status=1
		AND r.type IN ('group','channel') AND r.is_post=0`
	if lock {
		q += " FOR UPDATE"
	}
	row, err := one(db, q, resourceID, userID, telegramID)
	if err != nil {
		return nil, err
	}
	if row == nil || telegramID <= 0 {
		return nil, catalogErr(404, "该群组或频道已不在你的列表中。")
	}
	if str(row["status"]) != "published" {
		return nil, catalogErr(403, "仅已发布的群组或频道可以更新资料。")
	}
	return row, nil
}

func (a *App) refreshPersonalResource(ctx context.Context, userID, resourceID, telegramID int64) (string, error) {
	before, err := personalRefreshSnapshot(a.DB, userID, resourceID, telegramID, false)
	if err != nil {
		return "", err
	}
	kind := str(before["type"])
	link, err := NormalizeResourceURL(str(before["url"]), kind)
	if err != nil || link != str(before["url"]) || hash(link) != str(before["url_hash"]) ||
		strings.Contains(strings.TrimPrefix(link, "https://t.me/"), "/") {
		return "", catalogErr(422, "收录链接需要核对，已保留原资料。")
	}
	bindings, err := query(a.DB, `SELECT chat_id,bound_url_hash FROM ts_telegram_chat_resources
		WHERE resource_id=? LIMIT 2`, resourceID)
	if err != nil {
		return "", err
	}
	if len(bindings) > 0 {
		if len(bindings) != 1 || str(bindings[0]["bound_url_hash"]) != hash(link) {
			return "", catalogErr(409, "群组或频道的绑定需要核对，已保留原资料。")
		}
		return a.enqueuePersonalChatRefresh(ctx, before, integer(bindings[0]["chat_id"]), telegramID)
	}

	// Unbound submissions may not have this bot installed. Only accept a
	// matching Telegram preview, never fallback titles or a changed chat type.
	preview, err := a.fetchTelegramMetadata(ctx, link)
	if err != nil || str(preview["type"]) != kind || boolean(preview["title_fallback"]) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", catalogErr(422, "暂时无法核实链接资料，已保留原资料。")
	}
	result, err := a.catalogTransaction(func(tx *sql.Tx) (Row, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		current, err := personalRefreshSnapshot(tx, userID, resourceID, telegramID, true)
		if err != nil {
			return nil, err
		}
		for _, field := range []string{"url", "url_hash", "type", "title", "description", "members", "tags", "updated_at"} {
			if str(current[field]) != str(before[field]) {
				return nil, catalogErr(409, "资料已发生变化，请重新打开详情后再试。")
			}
		}
		changes := Row{}
		for _, field := range []string{"title", "description"} {
			if text := strings.TrimSpace(str(preview[field])); text != "" && text != str(current[field]) {
				changes[field] = text
			}
		}
		if n := telegramChatMembers(kind, preview); n > 0 && n != integer(current["members"]) {
			changes["members"] = n
		}
		merged := catalogMerge(current, changes)
		if tags := catalogMetadataTags(str(merged["title"]), str(merged["description"]), str(current["tags"])); tags != str(current["tags"]) {
			changes["tags"] = tags
		}
		if len(changes) == 0 {
			return Row{"updated": false}, nil
		}
		changes["updated_at"] = now()
		if err = catalogUpdate(tx, "resources", resourceID, changes); err != nil {
			return nil, err
		}
		if err = updateResourceSearchTerms(tx, resourceID, catalogMerge(current, changes), true); err != nil {
			return nil, err
		}
		return Row{"updated": true}, catalogAudit(tx, 0, "个人中心更新资料", fmt.Sprintf("资源 #%d · 用户 #%d", resourceID, userID))
	})
	if err != nil {
		return "", err
	}
	if !boolean(result["updated"]) {
		return "资料已是最新。", nil
	}
	return "资料已更新。", nil
}

func (a *App) enqueuePersonalChatRefresh(ctx context.Context, resource Row, chatID, telegramID int64) (string, error) {
	pinned, ok := ctx.Value(botUpdateCredentialContextKey{}).(botUpdateCredential)
	botID := pinned.botID
	if !ok {
		credentials, err := a.botCredentials()
		if err != nil {
			return "", err
		}
		botID = botCredentialID(credentials)
	}
	if botID <= 0 || chatID >= 0 {
		return "", catalogErr(409, "暂时无法核实机器人与群组或频道的绑定。")
	}
	chat := Row{"id": chatID, "type": resource["type"], "title": resource["title"]}
	if str(chat["type"]) == "group" {
		if _, err := a.groupPanelActor(ctx, botID, chat, Row{"id": telegramID}); err != nil {
			return "", err
		}
	} else {
		member, err := a.telegramForBot(ctx, botID, "getChatMember", Row{"chat_id": chatID, "user_id": telegramID})
		if err != nil || (str(member["status"]) != "creator" && str(member["status"]) != "administrator") {
			return "", catalogErr(403, "请使用当前频道的管理员账号更新资料。")
		}
	}
	// Recheck after the Telegram round trip. A private message ID is not part
	// of the group's replay sequence; the panel path retains its high-water mark.
	current, err := one(a.DB, `SELECT r.id FROM ts_resources r JOIN ts_users u ON u.id=r.owner_id
		JOIN ts_telegram_chat_resources b ON b.resource_id=r.id
		WHERE r.id=? AND r.owner_id=? AND u.telegram_id=? AND u.status=1
		AND r.type=? AND r.status='published' AND r.is_post=0 AND r.url_hash=?
		AND b.chat_id=? AND b.bound_url_hash=?`, resource["id"], resource["owner_id"], telegramID,
		resource["type"], resource["url_hash"], chatID, resource["url_hash"])
	if err != nil {
		return "", err
	}
	if current == nil {
		return "", catalogErr(409, "资料已发生变化，请重新打开详情后再试。")
	}
	job, err := a.enqueueChatMetadataRefreshRequest(ctx, botID, chat, telegramID, 1, true)
	if err != nil {
		return "", err
	}
	switch {
	case boolean(job["coalesced"]):
		return "资料正在更新中，请稍后重新查看。", nil
	case boolean(job["cooldown"]):
		return "近期已请求更新，请稍后再试。", nil
	default:
		return "资料更新已排队，请稍后重新查看。", nil
	}
}
