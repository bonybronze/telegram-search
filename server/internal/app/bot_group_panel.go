package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
)

// Management buttons contain their chat ID. They are never portable to another
// chat, and every click checks the current actor rather than the panel opener.
func groupPanelData(chatID int64, action string) string {
	return fmt.Sprintf("g:%d:%s", chatID, action)
}

func (a *App) groupPanelButton(chatID int64, text, action, icon string) Row {
	return a.iconButton(icon, Row{"text": text, "callback_data": groupPanelData(chatID, action)})
}

func (a *App) groupPanelMarkup(ctx context.Context, botID int64, chat, group Row) Row {
	id := integer(chat["id"])
	b := func(text, action, icon string) Row { return a.groupPanelButton(id, text, action, icon) }
	switchButton := b("关闭群搜索", "set:search_enabled:0", "lock")
	searchLabel := "立即搜索"
	if !groupSearchEnabled(group) {
		switchButton = b("开启群搜索", "set:search_enabled:1", "search")
		searchLabel = "搜索已关闭"
	}
	buttons := [][]Row{
		{switchButton},
		{b(searchLabel, "search", "search"), b("管理本群", "home", "settings"), b("重新检查权限", "check", "refresh")},
		{b("广告拦截", "ads", "lock"), b("搜索验证", "verify", "search"), b("新人验证", "join", "user")},
		{b("欢迎设置", "welcome", "group"), b("消息限制", "limits", "file"), b("更新群资料", "update", "refresh")},
		{b("定时群发", "schedule", "clock"), b("关键词回复", "autoreply", "bot")},
	}
	if a.DB == nil {
		return Row{"inline_keyboard": buttons}
	}
	if credentials, err := a.botCredentials(); err == nil && botCredentialID(credentials) == botID {
		if link := botGroupAuthorizationURL(str(object(credentials["bot"])["username"])); link != "" {
			buttons = append(buttons, []Row{a.iconButton("telegram", Row{"text": "添加到群聊 / 授权管理员", "url": link})})
		}
	}
	return Row{"inline_keyboard": buttons}
}

// botGroupStart stays reachable while the bot awaits administrator privileges.
// Only authenticated management callbacks can change the displayed settings.
func (a *App) botGroupStart(ctx context.Context, m Row, botID int64) error {
	chat := object(m["chat"])
	if botID <= 0 || integer(chat["id"]) >= 0 || !slices.Contains([]string{"group", "supergroup"}, str(chat["type"])) {
		return nil
	}
	if a.RateLimit(fmt.Sprintf("group-start:%d:%d:%d", botID, integer(chat["id"]), integer(object(m["from"])["id"])), 4, 60) != nil {
		return nil
	}
	if a.RateLimit(fmt.Sprintf("group-start-chat:%d:%d", botID, integer(chat["id"])), 20, 60) != nil {
		return nil
	}
	group, err := a.rememberSecurityGroup(botID, chat, 0)
	if err != nil {
		return err
	}
	status := "请将机器人设为管理员，并授予删除消息、封禁成员、置顶消息这三项权限，再点击「重新检查权限」。"
	if !groupSearchEnabled(group) {
		status = "群搜索已关闭。管理员可点击「开启群搜索」恢复；群管理功能继续生效。"
	} else if boolean(group["search_ready"]) && str(group["status"]) == "administrator" {
		status = "群搜索已开启，直接发送关键词即可搜索。"
	}
	params := catalogMerge(replyContext(m), Row{"chat_id": chat["id"], "text": "群搜索与安全管理\n\n" + status + "\n支持广告拦截、新人验证、欢迎语、定时群发和关键词回复。\n\n群主和当前管理员可以配置群管自动化。", "reply_markup": a.groupPanelMarkup(ctx, botID, chat, group), "link_preview_options": Row{"is_disabled": true}})
	err = a.sendGroupPanelMessage(ctx, botID, params)
	// A terminal Telegram rejection can still complete the queue item. Log
	// delivery separately without recording a message, username or chat ID.
	if updateID := integer(m["_update_id"]); updateID > 0 {
		var te *TelegramError
		code := 0
		if errors.As(err, &te) {
			code = te.Code
		}
		log.Printf("Bot group start: update=%d sent=%t telegram_error=%d", updateID, err == nil, code)
	}
	return err
}

func (a *App) sendGroupPanelMessage(ctx context.Context, botID int64, params Row) error {
	_, err := a.telegramForBot(ctx, botID, "sendMessage", params)
	var telegramErr *TelegramError
	if params["reply_parameters"] != nil && errors.As(err, &telegramErr) && telegramErr.Code == 400 {
		description := strings.ToLower(telegramErr.Description)
		if strings.Contains(description, "message to be replied") || strings.Contains(description, "reply message not found") {
			params = catalogMerge(params, Row{})
			delete(params, "reply_parameters")
			_, err = a.telegramForBot(ctx, botID, "sendMessage", params)
		}
	}
	return err
}

func (a *App) answerGroupPanel(ctx context.Context, cb Row, botID int64, text string, alert bool) error {
	_, err := a.telegramForBot(ctx, botID, "answerCallbackQuery", Row{"callback_query_id": cb["id"], "text": text, "show_alert": alert, "cache_time": 0})
	var telegramErr *TelegramError
	if errors.As(err, &telegramErr) && (telegramErr.Code == 400 || telegramErr.Code == 403) {
		return nil
	}
	return err
}

func (a *App) groupPanelActor(ctx context.Context, botID int64, chat, user Row) (Row, error) {
	return a.requireGroupPanelActor(ctx, botID, chat, user, true)
}

func (a *App) requireGroupPanelActor(ctx context.Context, botID int64, chat, user Row, allowInviter bool) (Row, error) {
	chatID, userID := integer(chat["id"]), integer(user["id"])
	if botID <= 0 || chatID >= 0 || userID <= 0 || boolean(user["is_bot"]) || !slices.Contains([]string{"group", "supergroup"}, str(chat["type"])) {
		return nil, catalogErr(403, "请以个人身份在需要管理的群内操作。")
	}
	group, err := one(a.DB, "SELECT * FROM ts_bot_groups WHERE bot_id=? AND chat_id=?", botID, chatID)
	if err != nil {
		return nil, err
	}
	member, err := a.telegramForBot(ctx, botID, "getChatMember", Row{"chat_id": chatID, "user_id": userID})
	if err != nil {
		return nil, catalogErr(403, "暂时无法核实管理身份，请稍后重试。")
	}
	inviter := allowInviter && group != nil && integer(group["inviter_id"]) == userID && groupPresent(member)
	if !inviter && str(member["status"]) != "administrator" && str(member["status"]) != "creator" {
		if !allowInviter {
			return nil, catalogErr(403, "只有群主和当前管理员可以配置群管自动化。")
		}
		return nil, catalogErr(403, "只有邀请机器人入群的人、群主和当前管理员可以管理本群。")
	}
	if group == nil {
		return a.rememberSecurityGroup(botID, chat, 0)
	}
	return group, nil
}

func groupPanelPage(page string) bool {
	return slices.Contains([]string{"home", "ads", "banconfirm", "verify", "join", "welcome", "limits", "words", "schedule", "autoreply"}, page)
}

// Explicit setting values make retries idempotent and prevent stale buttons
// from accidentally inverting a change another administrator just made.
func groupPanelChanges(action string) (Row, string, error) {
	if action == "preset:strict" {
		return Row{"ad_mode": "strict", "block_forwards": 1, "message_max_chars": 50, "message_max_lines": 3, "block_link_buttons": 1, "block_repeats": 1}, "ads", nil
	}
	if action == "preset:off" {
		return Row{"ad_mode": "off", "block_forwards": 0, "block_media": 0, "message_max_chars": 200, "message_max_lines": 0, "block_link_buttons": 0, "block_repeats": 0, "flood_limit": 0}, "ads", nil
	}
	parts := strings.Split(action, ":")
	if len(parts) != 3 || parts[0] != "set" {
		return nil, "", catalogErr(422, "按钮无效，请重新打开群管理面板。")
	}
	pages := map[string]string{"search_enabled": "home", "ad_mode": "ads", "spam_ban_users": "ads", "block_forwards": "ads", "block_media": "ads", "block_link_buttons": "ads", "block_repeats": "ads", "flood_limit": "ads", "message_max_chars": "limits", "message_max_lines": "limits", "cleanup_service_messages": "welcome", "welcome_enabled": "welcome", "verify_mode": "verify", "join_verify_mode": "join", "announcements_enabled": "schedule", "keyword_replies_enabled": "autoreply"}
	page := pages[parts[1]]
	if page == "" {
		return nil, "", catalogErr(422, "这个设置不能通过当前按钮修改。")
	}
	values, err := validateGroupSettings(Row{parts[1]: parts[2]})
	return values, page, err
}

func groupPanelState(enabled bool) string {
	if enabled {
		return "已开启"
	}
	return "已关闭"
}

func (a *App) groupPanelView(ctx context.Context, botID int64, group Row, page string) Row {
	id := integer(group["chat_id"])
	b := func(text, action, icon string) Row { return a.groupPanelButton(id, text, action, icon) }
	var rows [][]Row
	setting := func(label, key string, choices ...string) {
		line := []Row{}
		for i := 0; i+1 < len(choices); i += 2 {
			text := choices[i]
			if str(group[key]) == choices[i+1] {
				text = "✓ " + text
			}
			line = append(line, b(label+text, "set:"+key+":"+choices[i+1], "settings"))
		}
		rows = append(rows, line)
	}
	title := "本群安全设置"
	body := "群搜索：" + groupSearchStatus(group)
	adLabels := map[string]string{"off": "已关闭", "links": "链接拦截", "keywords": "关键词拦截", "strict": "链接与关键词"}
	switch page {
	case "banconfirm":
		title = "确认开启删除并封禁"
		body = "仅对垃圾信息规则命中生效，包括联系人名片等严格规则。仅字数、媒体等普通限制不触发封禁。\n\n超级群中的普通成员将被永久封禁，无法自行重新入群；需群管理员在 Telegram 中解除。超级群封禁还会清除该成员的历史消息，解封无法恢复消息。普通群执行移除，重新加入限制以 Telegram 为准，建议使用超级群。\n群主、管理员免拦截，频道代发消息不会按伪造的用户身份封禁。\n\n需要机器人具有删除消息、限制成员权限。关闭开关不会解除已有封禁。垃圾拦截总开关关闭时暂停生效。"
		rows = append(rows, []Row{b("确认开启删除并封禁", "set:spam_ban_users:1", "lock"), b("取消", "ads", "left")})
	case "ads":
		title = "广告拦截"
		body = "广告规则：" + adLabels[str(group["ad_mode"])] + "\n转发拦截：" + groupPanelState(boolean(group["block_forwards"])) + "　媒体拦截：" + groupPanelState(boolean(group["block_media"])) + "\n链接按钮：" + groupPanelState(boolean(group["block_link_buttons"])) + "　重复消息：" + groupPanelState(boolean(group["block_repeats"])) + fmt.Sprintf("\n消息上限：%d 字 / %d 行（字数默认 200，0 不限制）\n防刷屏：每人 10 秒 %d 条（0 关闭）", integer(group["message_max_chars"]), integer(group["message_max_lines"]), integer(group["flood_limit"]))
		body += "\n垃圾信息自动删除：" + groupPanelState(boolean(group["spam_enabled"])) + "\n联系人名片拦截：" + groupPanelState(boolean(group["spam_enabled"]) && boolean(group["spam_block_contacts"]))
		body += "\n\n严格预设：链接与关键词、转发、链接按钮、重复消息，最多 50 字 / 3 行。关键词仅匹配你配置的词表。可能拦截正常消息，请按群用途选择。\n群主和管理员免拦截；命中后删除该消息，不回复搜索结果。"
		body += "\n垃圾信息规则在后台「群组安全」单独配置，关闭附加限制不会关闭垃圾拦截。"
		banLabel := "仅删除"
		if boolean(group["spam_ban_users"]) {
			banLabel = "删除并封禁（超级群永久）"
			if !boolean(group["spam_enabled"]) {
				banLabel += "（垃圾拦截已关闭，暂停生效）"
			}
		}
		body += "\n垃圾处理：" + banLabel + "\n封禁仅针对垃圾规则，超级群封禁会连带清除该成员历史消息。"
		rows = append(rows, []Row{b("仅删除垃圾信息", "set:spam_ban_users:0", "settings"), b("删除并封禁…", "banconfirm", "lock")})
		rows = append(rows, []Row{b("启用严格预设", "preset:strict", "lock"), b("关闭附加限制", "preset:off", "settings")})
		setting("", "ad_mode", "关闭广告", "off", "拦截链接", "links", "拦截词表", "keywords", "链接＋词表", "strict")
		setting("转发", "block_forwards", "拦截", "1", "放行", "0")
		setting("媒体", "block_media", "拦截", "1", "放行", "0")
		setting("链接按钮", "block_link_buttons", "拦截", "1", "放行", "0")
		setting("重复消息", "block_repeats", "拦截", "1", "放行", "0")
		setting("", "flood_limit", "防刷：6 条/10 秒", "6", "关闭防刷", "0")
		rows = append(rows, []Row{b("字数与行数", "limits", "file"), b("词表与允许域名", "words", "edit")})
	case "limits":
		title = "消息长度限制"
		body = fmt.Sprintf("当前字数上限：%d 字\n当前行数上限：%d 行\n\n默认 200 字，超过即按超长广告删除，不依赖关键词；你可以调整，0 表示关闭字数限制。正文和图片说明都检查，中文、字母、数字分别计数。\n群主和管理员免群消息拦截。搜索词仍遵循系统搜索长度限制。", integer(group["message_max_chars"]), integer(group["message_max_lines"]))
		setting("", "message_max_chars", "50 字", "50", "100 字", "100", "200 字（默认）", "200", "不限字数", "0")
		setting("", "message_max_lines", "3 行", "3", "5 行", "5", "10 行", "10", "不限行数", "0")
		body += "\n\n自定义字数：/maxlength 200"
	case "verify", "join":
		key := "verify_mode"
		title = "搜索验证"
		allowOverride := true
		if page == "join" {
			key, title = "join_verify_mode", "新人入群验证"
			body = "当前选择：" + securityModeNames[str(group[key])] + "\n新人先被限制发言，点击欢迎消息进入机器人私聊完成验证，通过后按群默认权限恢复。\n需要超级群组与限制成员权限。"
		} else {
			policy, origin := Row{"mode": group[key]}, "本群设置"
			if a.DB != nil {
				policy = a.securityPolicy(botID, id)
				allowOverride = boolean(a.securitySettings()["allow_group_override"])
			}
			if !allowOverride {
				origin = "总后台统一管理（本群不能修改）"
			} else if str(group[key]) == "inherit" {
				origin = "继承总后台"
			}
			body = "实际生效：" + securityModeNames[str(policy["mode"])] + "\n规则来源：" + origin + "\n\n验证通过后继续本次搜索。"
			if allowOverride {
				setting("", key, "继承后台", "inherit", "关闭验证", "off")
			}
		}
		if allowOverride || page == "join" {
			setting("", key, "点击按钮", "button", "选择 emoji", "emoji", "顺序 emoji", "sequence")
			setting("", key, "图片字母数字", "text", "四则运算", "math", "随机组合", "random")
		}
		if page == "join" {
			setting("", key, "关闭新人验证", "off")
		}
	case "welcome":
		title = "欢迎与进退群提示"
		body = "新人欢迎：" + groupPanelState(boolean(group["welcome_enabled"])) + "\n删除进退群系统提示：" + groupPanelState(boolean(group["cleanup_service_messages"])) + "\n\n欢迎语支持昵称、用户名、群名、人数与当前时间等标签，可在后台群管理编辑模板。\n新人验证开启时，会保留必要的验证入口。系统提示清理只删除进退群服务消息。"
		setting("欢迎语", "welcome_enabled", "开启", "1", "关闭", "0")
		setting("进退群提示", "cleanup_service_messages", "删除", "1", "保留", "0")
	case "words":
		title = "词表与域名允许名单"
		body = "仅匹配自己配置的词表，不自动判断或封禁所谓“骗子”。\n\n设置关键词：\n/adwords 关键词一|关键词二\n清空关键词：/adwords clear\n\n允许特定域名及其子域名：\n/allowdomain example.com|example.org\n清空允许名单：/allowdomain clear\n\n当前词表：\n" + clip(str(group["ad_keywords"]), 500) + "\n\n允许域名：\n" + clip(str(group["allow_domains"]), 500)
	case "schedule":
		title = "定时群发"
		body = "定时群发：" + groupPanelState(boolean(group["announcements_enabled"]))
		if a.DB != nil {
			if summary, err := a.groupAnnouncementList(group); err == nil {
				body += fmt.Sprintf("\n已配置 %d 条，额度 %d 条", integer(summary["total"]), integer(summary["limit"]))
			}
		}
		body += "\n\n发送 /schedule 查看任务和管理命令。\n每日发送：/schedule add daily 09:00 | 每日公告 | 公告内容\n间隔发送：/schedule add interval 60 | 温馨提示 | 提示内容\n每日时间使用北京时间，间隔单位为分钟。"
		setting("定时群发", "announcements_enabled", "开启", "1", "关闭", "0")
	case "autoreply":
		title = "关键词自动回复"
		body = "关键词回复：" + groupPanelState(boolean(group["keyword_replies_enabled"])) +
			"\n\n默认模糊匹配，消息包含关键词即触发。精准匹配要求整条消息符合关键词。命中后引用原消息回复。\n\n发送 /autoreply 查看规则和管理命令。\n添加：/autoreply add 关键词 | 回复内容\n精准：/autoreply add exact 关键词 | 回复内容"
		setting("关键词回复", "keyword_replies_enabled", "开启", "1", "关闭", "0")
	default:
		body += "\n广告拦截：" + adLabels[str(group["ad_mode"])] + "\n新人验证：" + securityModeNames[str(group["join_verify_mode"])] + "\n入群欢迎：" + groupPanelState(boolean(group["welcome_enabled"])) +
			"\n定时群发：" + groupPanelState(boolean(group["announcements_enabled"])) + "\n关键词回复：" + groupPanelState(boolean(group["keyword_replies_enabled"])) +
			"\n\n群搜索关闭后，群管功能仍按各自的设置运行。"
		rows = rowsOfRows(a.groupPanelMarkup(ctx, botID, Row{"id": id}, group)["inline_keyboard"])
	}
	if page != "home" && page != "" {
		rows = append(rows, []Row{b("返回群管理", "home", "group"), b("刷新状态", page, "refresh")})
	}
	return Row{"text": title + " · " + clip(str(group["title"]), 50) + "\n\n" + body, "reply_markup": Row{"inline_keyboard": rows}, "link_preview_options": Row{"is_disabled": true}}
}

func rowsOfRows(value any) [][]Row {
	if rows, ok := value.([][]Row); ok {
		return rows
	}
	var rows [][]Row
	for _, line := range array(value) {
		rows = append(rows, rowsOf(line))
	}
	return rows
}

func (a *App) sendGroupPanel(ctx context.Context, m Row, botID int64, page string) error {
	if len(object(m["sender_chat"])) > 0 {
		return catalogErr(403, "请使用个人身份发送群管理命令。")
	}
	group, err := a.groupPanelActor(ctx, botID, object(m["chat"]), object(m["from"]))
	if err != nil {
		return err
	}
	if _, err = a.refreshGroupSearchPermissions(ctx, botID, object(m["chat"])); err != nil {
		return err
	}
	group, err = one(a.DB, "SELECT * FROM ts_bot_groups WHERE id=?", group["id"])
	if err != nil {
		return err
	}
	if group == nil {
		return catalogErr(404, "本群配置已不存在，请重新打开群管理。")
	}
	if !groupPanelPage(page) {
		page = "home"
	}
	params := catalogMerge(replyContext(m), a.groupPanelView(ctx, botID, group, page))
	if boolean(m["_group_settings_saved"]) {
		params["text"] = "群设置已保存\n\n" + str(params["text"])
	}
	params["chat_id"] = group["chat_id"]
	err = a.sendGroupPanelMessage(ctx, botID, params)
	return err
}

func groupPanelCallbackAction(cb Row, botID int64) (string, error) {
	parts := strings.SplitN(str(cb["data"]), ":", 3)
	m, user := object(cb["message"]), object(cb["from"])
	chat, author := object(m["chat"]), object(m["from"])
	if len(parts) != 3 || parts[0] != "g" {
		return "", catalogErr(422, "按钮无效，请重新发送 /groupsettings。")
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id >= 0 || id != integer(chat["id"]) || botID <= 0 ||
		integer(author["id"]) != botID || !boolean(author["is_bot"]) || integer(m["message_id"]) <= 0 ||
		integer(user["id"]) <= 0 || boolean(user["is_bot"]) ||
		!slices.Contains([]string{"group", "supergroup"}, str(chat["type"])) ||
		m["forward_origin"] != nil || m["forward_date"] != nil {
		return "", catalogErr(403, "这个管理按钮不属于当前群，请在目标群重新打开管理面板。")
	}
	return parts[2], nil
}

func (a *App) groupPanelCallback(ctx context.Context, cb Row, botID int64) error {
	action, err := groupPanelCallbackAction(cb, botID)
	if err != nil {
		return err
	}
	m, user := object(cb["message"]), object(cb["from"])
	chat := object(m["chat"])
	if err = a.RateLimit(fmt.Sprintf("group-panel:%d:%d:%d", botID, integer(chat["id"]), integer(user["id"])), 30, 60); err != nil {
		return err
	}
	if err = a.RateLimit(fmt.Sprintf("group-panel-chat:%d:%d", botID, integer(chat["id"])), 90, 60); err != nil {
		return err
	}
	if action == "search" {
		if err := a.requireGroupSearchEnabled(botID, integer(chat["id"])); err != nil {
			return err
		}
		return a.answerGroupPanel(ctx, cb, botID, "请直接在本群发送关键词，例如：服务器、技术交流。机器人会回复对应的搜索结果。", true)
	}
	automation := action == "schedule" || action == "autoreply" ||
		strings.HasPrefix(action, "set:announcements_enabled:") || strings.HasPrefix(action, "set:keyword_replies_enabled:")
	group, err := a.requireGroupPanelActor(ctx, botID, chat, user, !automation)
	if err != nil {
		return err
	}
	page, notice := action, ""
	if action == "update" {
		if err = a.answerGroupPanel(ctx, cb, botID, "正在提交资料更新请求。", false); err != nil {
			return err
		}
		return a.botChatUpdateFromPanel(ctx, catalogMerge(m, Row{"from": user}), botID)
	}
	if action == "check" {
		missing, checkErr := a.refreshGroupSearchPermissions(ctx, botID, chat)
		if checkErr != nil {
			return checkErr
		}
		notice = "权限检查通过。"
		if missing != "" {
			notice = "仍缺少权限：" + missing
		}
		page = "home"
	} else if !groupPanelPage(action) {
		var changes Row
		changes, page, err = groupPanelChanges(action)
		if err != nil {
			return err
		}
		if _, ok := changes["verify_mode"]; ok && !boolean(a.securitySettings()["allow_group_override"]) {
			return catalogErr(403, "总后台已统一管理搜索验证，本群不能覆盖。")
		}
		if err = a.checkGroupCapabilities(ctx, group, changes); err != nil {
			return err
		}
		if _, err = a.saveGroupSettings(integer(group["id"]), changes, 0, integer(user["id"])); err != nil {
			return err
		}
		notice = "设置已保存。"
		if enabled, settingSearch := changes["search_enabled"]; settingSearch && boolean(enabled) {
			if _, err = a.refreshGroupSearchPermissions(ctx, botID, chat); err != nil {
				return err
			}
		}
	}
	group, err = one(a.DB, "SELECT * FROM ts_bot_groups WHERE id=?", group["id"])
	if err != nil || group == nil {
		return err
	}
	if strings.HasPrefix(action, "set:search_enabled:") {
		notice = "群搜索：" + groupSearchStatus(group)
	} else if action == "check" && notice == "权限检查通过。" {
		notice += "群搜索：" + groupSearchStatus(group)
	}
	params := catalogMerge(a.groupPanelView(ctx, botID, group, page), Row{"chat_id": chat["id"], "message_id": m["message_id"]})
	_, err = a.telegramForBot(ctx, botID, "editMessageText", params)
	var telegramErr *TelegramError
	if errors.As(err, &telegramErr) && telegramErr.Code == 400 {
		description := strings.ToLower(telegramErr.Description)
		if strings.Contains(description, "message is not modified") {
			err = nil
		} else if strings.Contains(description, "message to edit not found") || strings.Contains(description, "message can't be edited") {
			return a.answerGroupPanel(ctx, cb, botID, "原管理消息已无法更新，请重新发送 /groupsettings。", true)
		}
	}
	if err != nil {
		return err
	}
	return a.answerGroupPanel(ctx, cb, botID, clip(notice, 190), action == "check")
}
