package app

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

const personalScope = "owner_id=? AND is_post=0 AND type IN ('group','channel')"
const personalPageSize = 5

// Use a cursor rather than scanning every earlier page of a large account.
func (a *App) personalPage(userID int64, cursor int64, previous bool) ([]Row, bool, bool, error) {
	args := []any{userID}
	where, order := "", " DESC"
	if cursor > 0 {
		where = " AND id<?"
		if previous {
			where, order = " AND id>?", " ASC"
		}
		args = append(args, cursor)
	}
	items, err := query(a.DB, "SELECT id,type,title,url FROM ts_resources WHERE "+personalScope+where+" ORDER BY id"+order+" LIMIT ?", append(args, personalPageSize+1)...)
	if err != nil {
		return nil, false, false, err
	}
	if cursor > 0 && len(items) == 0 {
		// The last item may just have been detached.
		return a.personalPage(userID, 0, false)
	}
	more := len(items) > personalPageSize
	if more {
		items = items[:personalPageSize]
	}
	if previous && cursor > 0 {
		slices.Reverse(items)
		return items, more, true, nil
	}
	return items, cursor > 0, more, nil
}

func personalLabel(r Row, field string, limit int) string {
	value := str(r[field])
	if _, private := telegramInviteURL(str(r["url"])); private {
		value = botSubmissionInviteRedactor(str(r["url"])).Replace(value)
	}
	value = strings.Join(strings.Fields(value), " ")
	if value == "" && field == "title" {
		value = str(ResourceTypes[str(r["type"])]) + " #" + str(r["id"])
	}
	return clip(value, limit)
}

func (a *App) personalView(s, p Row, balance string) (string, [][]Row, error) {
	userID, telegramID := integer(s["user_id"]), integer(s["telegram_user_id"])
	profile, err := one(a.DB, `SELECT u.created_at, COALESCE(NULLIF(TRIM(t.display_name),''),u.display_name) nickname, t.username
		FROM ts_users u LEFT JOIN ts_telegram_profiles t ON t.user_id=u.id AND t.telegram_id=u.telegram_id
		WHERE u.id=? AND u.telegram_id=? AND u.status=1`, userID, telegramID)
	if err != nil {
		return "", nil, err
	}
	if profile == nil {
		return "", nil, cErr(403, "账号状态已变更，请重新打开个人中心。")
	}
	info := object(p["personal"])
	username := "未设置"
	if name := str(profile["username"]); name != "" {
		username = "@" + strings.TrimPrefix(name, "@")
	}
	text := a.iconHTML("user") + " <b>个人中心</b>\n\n" +
		"昵称：" + escape(profile["nickname"]) + "\n用户名：" + escape(username) +
		"\n账户 ID：<code>" + str(telegramID) + "</code>\n注册时间：" + str(profile["created_at"]) +
		"\n可用余额：<b>" + balance + " USDT</b>\n\n"
	if notice := str(info["notice"]); notice != "" {
		text += a.iconHTML("check") + " " + escape(notice) + "\n\n"
	}
	text += a.iconHTML("group") + " <b>我的群组与频道</b>\n点击进入列表查看详情和管理选项。"
	button := func(label, action, icon string) Row { return a.botCommerceButton(s, label, action, icon) }
	var rows [][]Row
	rows = append(rows, []Row{button("查看我的群组与频道", "myresources", "group")})
	rows = append(rows, []Row{button("我的钱包", "home", "user"), button("我的提交记录", "submissions1", "file")},
		[]Row{button("邀请赚钱", "affiliate", "star"), button("刷新资料", "my", "refresh")}, a.homeRow())
	return text, rows, nil
}

func (a *App) personalListView(s, p Row) (string, [][]Row, error) {
	info := object(p["personal"])
	items, prev, next, err := a.personalPage(integer(s["user_id"]), integer(info["cursor"]), boolean(info["previous"]))
	if err != nil {
		return "", nil, err
	}
	button := func(label, action, icon string) Row { return a.botCommerceButton(s, label, action, icon) }
	text := a.iconHTML("group") + " <b>我的群组与频道</b>\n"
	if len(items) == 0 {
		text += "暂无归属的群组或频道。发送 /add 提交链接，或查看下方提交记录。"
	} else {
		text += "点击名称查看收录详情及管理选项。"
	}
	var rows [][]Row
	for _, item := range items {
		kind := str(item["type"])
		rows = append(rows, []Row{button(str(ResourceTypes[kind])+" · "+personalLabel(item, "title", 24), "myitem"+str(item["id"]), kind)})
	}
	var nav []Row
	if prev {
		nav = append(nav, button("上一页", "myprev"+str(items[0]["id"]), "left"))
	}
	if next {
		nav = append(nav, button("下一页", "mynext"+str(items[len(items)-1]["id"]), "right"))
	}
	if len(nav) > 0 {
		rows = append(rows, nav)
	}
	rows = append(rows, []Row{button("返回个人中心", "mycenter", "left")})
	return text, rows, nil
}

func (a *App) personalResource(s Row, id int64) (Row, error) {
	return one(a.DB, `SELECT id,title,type,url,url_hash,description,members,tags,status,created_at,updated_at
		FROM ts_resources WHERE id=? AND `+personalScope+` AND EXISTS (
		SELECT 1 FROM ts_users WHERE id=ts_resources.owner_id AND telegram_id=? AND status=1)`, id, s["user_id"], s["telegram_user_id"])
}

// Detach only the catalog owner. Do not invoke resource deletion, alter
// Telegram group membership or change submission and indexing history.
func (a *App) detachPersonalResource(s, info Row) error {
	_, err := cTx(a, func(tx *sql.Tx) (Row, error) {
		result, err := tx.Exec(`UPDATE ts_resources SET owner_id=NULL WHERE id=? AND url_hash=? AND `+personalScope+`
			AND EXISTS (SELECT 1 FROM ts_users WHERE id=ts_resources.owner_id AND telegram_id=? AND status=1)`,
			info["id"], info["hash"], s["user_id"], s["telegram_user_id"])
		if err != nil {
			return nil, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if count != 1 {
			return nil, cErr(409, "归属已变更，请重新查看个人中心。")
		}
		return nil, bumpCatalogVersion(tx)
	})
	return err
}

func (a *App) personalAction(ctx context.Context, s, p Row, action string) error {
	state := str(s["state"])
	info := object(p["personal"])
	invalid := cErr(409, "此操作已失效，请发送 /my 重新打开个人中心。")
	if action == "my" {
		delete(p, "personal")
		s["state"] = "personal"
		return nil
	}
	if state == "personal" {
		if action == "myresources" {
			p["personal"] = Row{}
			s["state"] = "personal_list"
			return nil
		}
		return invalid
	}
	if state == "personal_list" {
		if action == "mycenter" {
			delete(p, "personal")
			s["state"] = "personal"
			return nil
		}
		for _, prefix := range []string{"myprev", "mynext"} {
			if suffix, found := strings.CutPrefix(action, prefix); found && integer(suffix) > 0 {
				p["personal"] = Row{"cursor": suffix, "previous": prefix == "myprev"}
				return nil
			}
		}
		suffix, found := strings.CutPrefix(action, "myitem")
		if !found || integer(suffix) <= 0 {
			return invalid
		}
		r, err := a.personalResource(s, integer(suffix))
		if err != nil {
			return err
		}
		if r == nil {
			return invalid
		}
		p["personal"] = Row{"cursor": info["cursor"], "previous": info["previous"], "id": str(r["id"]), "hash": r["url_hash"]}
		s["state"] = "personal_detail"
		return nil
	}
	if !strings.HasPrefix(state, "personal_") || integer(info["id"]) <= 0 {
		return invalid
	}
	delete(info, "notice")
	if action == "mylist" || (action == "myconfirm" && state == "personal_confirm") {
		page := Row{"cursor": info["cursor"], "previous": info["previous"]}
		if action == "myconfirm" {
			if err := a.detachPersonalResource(s, info); err != nil {
				return err
			}
			page["notice"] = "已解除归属，收录和提交记录已保留。"
		}
		s["state"], p["personal"] = "personal_list", page
		return nil
	}
	r, err := a.personalResource(s, integer(info["id"]))
	if err != nil {
		return err
	}
	if r == nil || str(r["url_hash"]) != str(info["hash"]) {
		return invalid
	}
	switch {
	case action == "mydetail":
		s["state"] = "personal_detail"
	case state == "personal_detail" && action == "mydetach":
		s["state"] = "personal_confirm"
	case state == "personal_detail" && action == "myupdate":
		notice, err := a.refreshPersonalResource(ctx, integer(s["user_id"]), integer(r["id"]), integer(s["telegram_user_id"]))
		if err != nil {
			return err
		}
		info["notice"] = notice
	case str(r["type"]) == "group" && ((state == "personal_detail" && action == "mygroup") || (state == "personal_group" && strings.HasPrefix(action, "mygroup"))):
		return a.personalGroupAction(ctx, s, p, r, action)
	default:
		return invalid
	}
	return nil
}

func (a *App) personalDetailView(s, p Row) (string, [][]Row, error) {
	info := object(p["personal"])
	r, err := a.personalResource(s, integer(info["id"]))
	if err != nil {
		return "", nil, err
	}
	button := func(label, action, icon string) Row { return a.botCommerceButton(s, label, action, icon) }
	back := []Row{button("返回列表", "mylist", "left")}
	if r == nil || str(r["url_hash"]) != str(info["hash"]) {
		return "资料或归属已变更，请返回列表重新选择。", [][]Row{back}, nil
	}
	kind := str(r["type"])
	label := str(ResourceTypes[kind])
	name := escape(personalLabel(r, "title", 180))
	switch str(s["state"]) {
	case "personal_group":
		if kind != "group" {
			return "该资源已不再是群组。", [][]Row{back}, nil
		}
		text, rows, err := a.personalGroupView(s, p, r)
		return text, append(rows, []Row{button("返回群组详情", "mydetail", "left")}), err
	case "personal_confirm":
		text := a.iconHTML("close") + " <b>解除" + label + "归属？</b>\n\n" + name + "\n\n确认后，这条记录将从个人中心移除。数据库收录、搜索状态和历史提交记录都会保留。"
		return text, [][]Row{{button("取消", "mydetail", "left"), button("确认解除归属", "myconfirm", "check")}}, nil
	}
	status := str(resourceStatuses[str(r["status"])])
	if status == "" {
		status = "未发布"
	}
	text := a.iconHTML(kind) + " <b>" + label + "详情</b> · #" + str(r["id"]) + "\n\n<b>" + name + "</b>\n"
	url, urlErr := NormalizeResourceURL(str(r["url"]), kind)
	_, private := telegramInviteURL(url)
	if private {
		text += "链接：私人邀请链接（已隐藏）\n"
	} else if urlErr == nil {
		text += "链接：<a href=\"" + escape(url) + "\">" + escape(url) + "</a>\n"
	}
	members := "暂未获取"
	if r["members"] != nil {
		members = str(integer(r["members"]))
	}
	text += "人数：" + members + "　状态：" + status + "\n"
	if tags := personalLabel(r, "tags", 255); tags != "" {
		text += "标签：" + escape(tags) + "\n"
	}
	if desc := personalLabel(r, "description", 600); desc != "" {
		text += "简介：" + escape(desc) + "\n"
	}
	text += "\n收录时间：" + str(r["created_at"]) + "\n最近更新：" + str(r["updated_at"])
	if notice := str(info["notice"]); notice != "" {
		text += "\n\n" + escape(notice)
	}
	var rows [][]Row
	var actions []Row
	if !private && urlErr == nil && str(r["status"]) == "published" {
		actions = append(actions, a.iconButton("link", Row{"text": "打开" + label, "url": url}))
	}
	if kind == "group" && str(r["status"]) == "published" {
		actions = append(actions, button("群管理", "mygroup", "settings"))
	}
	if len(actions) > 0 {
		rows = append(rows, actions)
	}
	actions = []Row{button("刷新详情", "mydetail", "refresh")}
	if str(r["status"]) == "published" {
		actions = append(actions, button("更新"+label+"资料", "myupdate", "edit"))
	}
	rows = append(rows, actions, []Row{back[0], button("解除归属", "mydetach", "close")})
	return text, rows, nil
}
