package app

import (
	"context"
	"strings"
)

// Only expose explicit, idempotent choices. In particular, a private callback
// must not double as an arbitrary group settings or moderation command.
var personalGroupSettings = map[string]string{
	"mygroupsearch0":  "set:search_enabled:0",
	"mygroupsearch1":  "set:search_enabled:1",
	"mygroupwelcome0": "set:welcome_enabled:0",
	"mygroupwelcome1": "set:welcome_enabled:1",
	"mygroupadsoff":   "set:ad_mode:off",
	"mygroupadslinks": "set:ad_mode:links",
	"mygroupadswords": "set:ad_mode:keywords",
	"mygroupadsboth":  "set:ad_mode:strict",
}

// A catalog submission is not a Telegram role. Resolve the chat independently
// of callback data; never infer its identity from a title or an invite code.
func (a *App) personalGroupChat(ctx context.Context, botID int64, resource Row) (Row, error) {
	link := str(resource["url"])
	linkHash := str(resource["url_hash"])
	if str(resource["type"]) != "group" || str(resource["status"]) != "published" ||
		integer(resource["id"]) <= 0 || link == "" || linkHash != hash(link) {
		return nil, catalogErr(403, "只能管理已收录并正常展示的群组。")
	}
	bindings, err := query(a.DB, `SELECT chat_id,bound_url_hash FROM ts_telegram_chat_resources WHERE resource_id=? LIMIT 2`, resource["id"])
	if err != nil {
		return nil, err
	}
	mismatch := catalogErr(409, "群组绑定已变化，请先在目标群发送 /update 更新资料，再重新打开群管理。")
	var target any
	if len(bindings) > 0 {
		if len(bindings) != 1 || str(bindings[0]["bound_url_hash"]) != linkHash || integer(bindings[0]["chat_id"]) >= 0 {
			return nil, mismatch
		}
		target = integer(bindings[0]["chat_id"])
	} else {
		canonical, err := NormalizeResourceURL(link, "group")
		username := strings.TrimPrefix(canonical, "https://t.me/")
		if err != nil || canonical != link || !userNamePattern.MatchString(username) {
			return nil, catalogErr(409, "暂时无法确认这个群组。请先将机器人添加到群内并发送 /update，再重新打开群管理。")
		}
		target = "@" + username
	}
	chat, err := a.telegramForBot(ctx, botID, "getChat", Row{"chat_id": target})
	if err != nil {
		return nil, catalogErr(403, "无法读取群组，请确认机器人还在群内并拥有管理员权限。")
	}
	id := integer(chat["id"])
	if id >= 0 || (str(chat["type"]) != "group" && str(chat["type"]) != "supergroup") {
		return nil, mismatch
	}
	if len(bindings) > 0 {
		if id != integer(bindings[0]["chat_id"]) {
			return nil, mismatch
		}
	} else {
		if telegramChatMetadataURL(chat) != link {
			return nil, mismatch
		}
		// A previously used name may now resolve to a different bound chat.
		other, err := one(a.DB, "SELECT resource_id FROM ts_telegram_chat_resources WHERE chat_id=?", id)
		if err != nil {
			return nil, err
		}
		if other != nil && integer(other["resource_id"]) != integer(resource["id"]) {
			return nil, mismatch
		}
	}
	return chat, nil
}

func (a *App) personalGroupAction(ctx context.Context, s, p, resource Row, action string) error {
	botID, actor := integer(s["bot_id"]), integer(s["telegram_user_id"])
	open := action == "mygroup"
	setting, change := personalGroupSettings[action]
	if botID <= 0 || actor <= 0 || integer(s["chat_id"]) != actor ||
		(open && str(s["state"]) != "personal_detail") ||
		(!open && (str(s["state"]) != "personal_group" || (!change && action != "mygroupcheck"))) {
		return catalogErr(403, "请在私聊中重新打开群管理。")
	}
	chat, err := a.personalGroupChat(ctx, botID, resource)
	if err != nil {
		return err
	}
	if !open && (integer(p["managed_chat"]) != integer(chat["id"]) || integer(p["managed_resource"]) != integer(resource["id"])) {
		return catalogErr(409, "目标群已变化，请返回详情重新打开群管理。")
	}
	group, err := a.groupPanelActor(ctx, botID, chat, Row{"id": actor})
	if err != nil {
		return err
	}
	if change {
		values, _, err := groupPanelChanges(setting)
		if err != nil {
			return err
		}
		if err = a.checkGroupCapabilities(ctx, group, values); err != nil {
			return err
		}
		// Recheck ownership after network calls, including when the user
		// changed the resource from a different session while we waited.
		owned, err := one(a.DB, `SELECT id FROM ts_resources WHERE id=? AND owner_id=? AND type='group'
			AND status='published' AND is_post=0 AND url_hash=?`, resource["id"], s["user_id"], resource["url_hash"])
		if err != nil {
			return err
		}
		if owned == nil {
			return catalogErr(409, "群组归属或资料已变化，请重新打开个人中心。")
		}
		if _, err = a.saveGroupSettings(integer(group["id"]), values, 0, actor); err != nil {
			return err
		}
	}
	if !change || action == "mygroupsearch1" {
		if _, err = a.refreshGroupSearchPermissions(ctx, botID, chat); err != nil {
			return err
		}
	}
	p["managed_chat"], p["managed_resource"] = chat["id"], resource["id"]
	s["state"] = "personal_group"
	return nil
}

func (a *App) personalGroupView(s, p, resource Row) (string, [][]Row, error) {
	if str(s["state"]) != "personal_group" || str(resource["type"]) != "group" || str(resource["status"]) != "published" ||
		integer(p["managed_resource"]) != integer(resource["id"]) || integer(p["managed_chat"]) >= 0 {
		return "", nil, catalogErr(409, "请重新打开群管理。")
	}
	group, err := one(a.DB, `SELECT search_enabled,search_ready,status,welcome_enabled,ad_mode
		FROM ts_bot_groups WHERE bot_id=? AND chat_id=?`, s["bot_id"], p["managed_chat"])
	if err != nil {
		return "", nil, err
	}
	if group == nil {
		return "", nil, catalogErr(404, "群设置已不存在，请重新打开群管理。")
	}
	name := strings.Join(strings.Fields(str(resource["title"])), " ")
	if _, private := telegramInviteURL(str(resource["url"])); private {
		name = botSubmissionInviteRedactor(str(resource["url"])).Replace(name)
	}
	mode := str(group["ad_mode"])
	adLabel := map[string]string{"off": "已关闭", "links": "拦截链接", "keywords": "拦截关键词", "strict": "链接与关键词"}[mode]
	text := a.iconHTML("settings") + " <b>群管理</b> · " + escape(clip(name, 55)) +
		"\n\n群搜索：" + groupSearchStatus(group) +
		"\n新人欢迎：" + groupPanelState(boolean(group["welcome_enabled"])) +
		"\n广告拦截：" + adLabel +
		"\n\n关闭搜索不影响群管。广告拦截使用本群词表，独立于垃圾信息自动删除。" +
		"\n更多设置请在群内发送 <code>/groupsettings</code>。"
	toggle := func(label, key, icon string, enabled bool) Row {
		if enabled {
			return a.botCommerceButton(s, "关闭"+label, "mygroup"+key+"0", icon)
		}
		return a.botCommerceButton(s, "开启"+label, "mygroup"+key+"1", icon)
	}
	ad := func(label, key, value string) Row {
		icon := "lock"
		if value == mode {
			icon = "check"
		}
		return a.botCommerceButton(s, label, "mygroupads"+key, icon)
	}
	rows := [][]Row{
		{toggle("群搜索", "search", "search", groupSearchEnabled(group)), toggle("新人欢迎", "welcome", "user", boolean(group["welcome_enabled"]))},
		{ad("拦截链接", "links", "links"), ad("拦截关键词", "words", "keywords")},
		{ad("链接与关键词", "both", "strict"), ad("关闭广告拦截", "off", "off")},
		{a.botCommerceButton(s, "重新检查权限", "mygroupcheck", "refresh")},
	}
	return text, rows, nil
}
