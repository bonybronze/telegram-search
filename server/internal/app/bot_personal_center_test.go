package app

import (
	"context"
	"strings"
	"testing"
)

func TestPersonalCenterPrivateFlowMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	ctx := context.Background()
	f := &botCommerceFixture{a: a, t: t, tgID: 7990535302, botID: 8023456111, nextMessage: 1000}
	a.TelegramCall = f.transport
	from := catalogMerge(f.from(), Row{"first_name": "技术<&>", "username": "example_owner"})
	user, err := a.telegramUser(from)
	if err != nil {
		t.Fatal(err)
	}
	owner := integer(user["id"])
	commerceCredit(t, a, owner, 12345678)
	show := func() Row {
		t.Helper()
		for i := len(f.calls) - 1; i >= 0; i-- {
			if str(f.calls[i]["method"]) == "sendMessage" || str(f.calls[i]["method"]) == "editMessageText" {
				return object(f.calls[i]["params"])
			}
		}
		t.Fatal("no panel was sent")
		return nil
	}
	open := func(id int64) {
		t.Helper()
		message := f.message(id, "/my")
		message["from"] = from
		if err := a.handleUpdate(ctx, Row{"message": message}, Row{"id": f.botID}); err != nil {
			t.Fatal(err)
		}
		f.state("personal")
	}
	open(1)
	for _, fragment := range []string{"个人中心", "技术&lt;&amp;&gt;", "@example_owner", "账户 ID：<code>7990535302</code>", "12.345678 USDT", "点击进入列表查看详情和管理选项"} {
		if !strings.Contains(str(show()["text"]), fragment) {
			t.Fatalf("missing %s in %v", fragment, show()["text"])
		}
	}
	if !strings.Contains(encode(show()["reply_markup"]), "查看我的群组与频道") {
		t.Fatal("personal center should include the resource list entry button")
	}
	if strings.Contains(encode(show()["reply_markup"]), ":myitem") {
		t.Fatal("personal center should open the resource list through a button")
	}
	privateURL := "https://t.me/+MyPrivateFixture"
	private := seedCatalogKeywordResource(t, a, Row{"owner_id": owner, "type": "channel", "url": privateURL, "url_hash": hash(privateURL), "title": "私密 MyPrivateFixture", "description": privateURL}, true)
	for i := 0; i < 4; i++ {
		seedCatalogKeywordResource(t, a, Row{"title": "测试频道" + str(i), "owner_id": owner}, true)
	}
	link := "https://t.me/my_test_group"
	group := seedCatalogKeywordResource(t, a, Row{"title": "蓝鲸交流 <组>", "description": "研发 & 设计", "type": "group", "tags": "代码", "members": 1234, "owner_id": owner, "url": link, "url_hash": hash(link)}, true)
	if _, err = a.DB.Exec("INSERT INTO ts_submissions (user_id,title,url,url_hash,type,description,status,resource_id,created_at) VALUES(?,?,?,?, 'group','','approved',?,?)", owner, "蓝鲸交流", link, hash(link), group, now()); err != nil {
		t.Fatal(err)
	}
	other := seedCatalogKeywordResource(t, a, Row{"title": "他人的频道", "owner_id": owner + 1}, true)
	seedCatalogKeywordResource(t, a, Row{"title": "他人的群", "owner_id": nil}, true)
	seedCatalogKeywordResource(t, a, Row{"type": "bot", "title": "不应列出机器人", "owner_id": owner}, true)
	postURL := "https://t.me/example_post/123"
	seedCatalogKeywordResource(t, a, Row{"title": "不应列出帖子", "owner_id": owner, "url": postURL, "url_hash": hash(postURL)}, true)
	open(2)
	if strings.Contains(encode(show()), ":myitem") || strings.Contains(encode(show()), "蓝鲸交流") {
		t.Fatal("owned resources should only appear after opening the list")
	}
	buttonAction := func(label string) string {
		t.Helper()
		for _, row := range rowsOfRows(object(show()["reply_markup"])["inline_keyboard"]) {
			for _, b := range row {
				if !strings.Contains(str(b["text"]), label) {
					continue
				}
				data := str(b["callback_data"])
				parts := botCommerceCallbackPattern.FindStringSubmatch(data)
				if parts == nil || len(data) > 64 || str(b["icon_custom_emoji_id"]) == "" {
					t.Fatal("invalid callback or missing icon", b)
				}
				return parts[3]
			}
		}
		t.Fatal("button missing", label, show())
		return ""
	}
	f.click(buttonAction("查看我的群组与频道"))
	f.state("personal_list")
	panel := encode(show())
	if strings.Contains(panel, "他人") || strings.Contains(panel, "不应列出") || strings.Contains(panel, "MyPrivateFixture") || strings.Count(panel, ":myitem") != 5 {
		t.Fatal("incorrect personal resource scope", panel)
	}
	f.click(buttonAction("下一页"))
	if strings.Contains(encode(show()), "MyPrivateFixture") || buttonAction("私密") != "myitem"+str(private) {
		t.Fatal("private list exposed invite or missed resource")
	}
	f.click(buttonAction("私密"))
	if strings.Contains(encode(show()), "MyPrivateFixture") || strings.Contains(encode(show()), "群管理") || !strings.Contains(encode(show()), "频道详情") {
		t.Fatal("private detail exposed group features or invite")
	}
	f.click(buttonAction("返回列表"))
	f.click(buttonAction("上一页"))
	s := f.state("personal_list")
	if err = a.personalAction(ctx, s, decode(str(s["payload"])), "myitem"+str(other)); err == nil {
		t.Fatal("forged foreign resource accepted")
	}
	f.click(buttonAction("蓝鲸交流"))
	f.state("personal_detail")
	for _, fragment := range []string{"群组详情", "&lt;组&gt;", "研发 &amp; 设计", link, "1234", "代码"} {
		if !strings.Contains(str(show()["text"]), fragment) {
			t.Fatalf("detail missing %s: %v", fragment, show())
		}
	}
	buttonAction("群管理")
	buttonAction("更新群组资料")
	s = f.session()
	if err = a.personalAction(ctx, s, decode(str(s["payload"])), "myconfirm"); err == nil {
		t.Fatal("confirmation bypassed")
	}
	f.click(buttonAction("解除归属"))
	f.state("personal_confirm")
	stale := f.callback("myconfirm")
	f.click(buttonAction("取消"))
	if err = a.botCommerceCallback(ctx, stale, f.botID); err == nil {
		t.Fatal("canceled button remained active")
	}
	f.click(buttonAction("解除归属"))
	wrong := f.callback("myconfirm")
	wrong["from"] = Row{"id": f.tgID + 1}
	if err = a.botCommerceCallback(ctx, wrong, f.botID); err == nil {
		t.Fatal("foreign callback accepted")
	}
	if r, err := a.personalResource(f.session(), group); err != nil || r == nil {
		t.Fatal("ownership cleared prematurely", err)
	}
	assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, a, Row{"q": "蓝鲸"}), group)
	confirm := f.callback(buttonAction("确认解除归属"))
	if err = a.botCommerceCallback(ctx, confirm, f.botID); err != nil {
		t.Fatal(err)
	}
	f.state("personal_list")
	if strings.Contains(encode(show()), "蓝鲸交流") || !strings.Contains(str(show()["text"]), "已解除归属") {
		t.Fatal("list did not refresh", show())
	}
	if err = a.botCommerceCallback(ctx, confirm, f.botID); err == nil {
		t.Fatal("duplicate confirmation accepted")
	}
	kept, err := one(a.DB, "SELECT r.id,r.owner_id,r.status,s.status AS approval FROM ts_resources r JOIN ts_submissions s ON s.resource_id=r.id WHERE r.id=? AND s.user_id=?", group, owner)
	if err != nil || kept == nil || kept["owner_id"] != nil || str(kept["status"]) != "published" || str(kept["approval"]) != "approved" {
		t.Fatal("detach damaged records", kept, err)
	}
	assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, a, Row{"q": "蓝鲸"}), group)
	f.click(buttonAction("返回个人中心"))
	f.state("personal")
	f.click(buttonAction("我的提交记录"))
	if !strings.Contains(str(show()["text"]), "蓝鲸交流") {
		t.Fatal("submission history disappeared")
	}
	open(3)
	f.click(buttonAction("查看我的群组与频道"))
	f.click(buttonAction("私密"))
	f.click(buttonAction("解除归属"))
	if _, err := a.DB.Exec("UPDATE ts_resources SET owner_id=? WHERE id=?", owner+1, private); err != nil {
		t.Fatal(err)
	}
	f.click("myconfirm")
	if n, err := cCount(a.DB, "SELECT COUNT(*) FROM ts_resources WHERE id=? AND owner_id=?", private, owner+1); err != nil || n != 1 {
		t.Fatal("stale confirmation detached a new owner's resource", err)
	}
}
