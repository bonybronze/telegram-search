package app

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPersonalResourceRefreshMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	ctx := context.Background()
	const tgID = int64(8234567801)
	u, err := a.telegramUser(Row{"id": tgID, "first_name": "个人中心"})
	if err != nil {
		t.Fatal(err)
	}
	owner := integer(u["id"])
	const link = "https://t.me/personal_refresh_fixture"
	id := seedCatalogKeywordResource(t, a, Row{
		"owner_id": owner, "url": link, "url_hash": hash(link), "type": "group",
		"title": "旧名称", "tags": "保留标签", "members": 199,
	}, true)
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unauthorized request to Telegram: %s", r.Method)
		return nil, nil
	})}
	for _, invalid := range [][3]int64{{owner + 1, id, tgID}, {owner, id, tgID + 1}} {
		if _, err := a.refreshPersonalResource(ctx, invalid[0], invalid[1], invalid[2]); err == nil {
			t.Fatal("accepted a different owner or Telegram identity")
		}
	}
	for _, fields := range []Row{
		{"type": "bot"}, {"status": "blocked"}, {"url": link + "/123", "url_hash": hash(link + "/123")},
	} {
		other := seedCatalogKeywordResource(t, a, catalogMerge(Row{"owner_id": owner, "title": "不可更新"}, fields), false)
		if _, err := a.refreshPersonalResource(ctx, owner, other, tgID); err == nil {
			t.Fatal("accepted ineligible resource", fields)
		}
	}
	catalogMetadataMockPreview(t, a, link, "星云观测交流群", "更新简介 #星云测绘")
	if _, err = a.refreshPersonalResource(ctx, owner, id, tgID); err != nil {
		t.Fatal(err)
	}
	r := catalogMetadataTestRecord(t, a, id)
	if str(r["title"]) != "星云观测交流群" || integer(r["members"]) != 123 || integer(r["owner_id"]) != owner {
		t.Fatal(r)
	}
	catalogMetadataAssertTags(t, r, "保留标签", "星云测绘")
	catalogMetadataAssertIndexed(t, a, id, "星云测绘")
	assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, a, Row{"q": "星云测绘"}), id)

	// The resource can be detached in a second session while Telegram is slow.
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if _, err := a.DB.Exec("UPDATE ts_resources SET owner_id=NULL WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		body := `<div class="tgme_page_title">过期预览</div><div class="tgme_page_extra">456 members</div>`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	if _, err = a.refreshPersonalResource(ctx, owner, id, tgID); err == nil {
		t.Fatal("detachment during preview should prevent stale writes")
	}
	if got := catalogMetadataTestRecord(t, a, id); str(got["title"]) != str(r["title"]) || got["owner_id"] != nil {
		t.Fatal(got)
	}
}

func TestPersonalResourceRefreshPrivateMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	ctx := withBotUpdateCredential(context.Background(), Row{"bot": Row{"id": chatRefreshFixtureBotID}})
	const tgID, chatID = int64(8234567802), int64(-1008234567802)
	u, err := a.telegramUser(Row{"id": tgID, "first_name": "个人中心"})
	if err != nil {
		t.Fatal(err)
	}
	owner := integer(u["id"])
	const link = "https://t.me/+PrivateFixtureABCD"
	id := seedCatalogKeywordResource(t, a, Row{
		"owner_id": owner, "url": link, "url_hash": hash(link), "type": "channel",
		"title": "私人频道", "members": 202,
	}, true)
	catalogMetadataMockPreview(t, a, link, "群组预览", "类型不匹配")
	if _, err := a.refreshPersonalResource(ctx, owner, id, tgID); err == nil || strings.Contains(err.Error(), "PrivateFixture") {
		t.Fatal("mismatched private preview accepted or exposed", err)
	}
	if got := catalogMetadataTestRecord(t, a, id); str(got["title"]) != "私人频道" || integer(got["members"]) != 202 {
		t.Fatal(got)
	}
	if _, err = a.DB.Exec(`INSERT INTO ts_telegram_chat_resources(chat_id,resource_id,bound_url_hash,updated_at)
		VALUES(?,?,?,?)`, chatID, id, hash(link), now()); err != nil {
		t.Fatal(err)
	}
	status := "member"
	a.TelegramCall = func(ctx context.Context, method string, params Row) (Row, error) {
		if method != "getChatMember" || integer(params["chat_id"]) != chatID || integer(params["user_id"]) != tgID {
			t.Fatalf("unexpected Telegram call %s %v", method, params)
		}
		return Row{"status": status}, nil
	}
	if _, err = a.refreshPersonalResource(ctx, owner, id, tgID); err == nil {
		t.Fatal("posting a link does not confer admin rights")
	}
	status = "administrator"
	if msg, err := a.refreshPersonalResource(ctx, owner, id, tgID); err != nil || !strings.Contains(msg, "排队") {
		t.Fatal(msg, err)
	}
	if msg, err := a.refreshPersonalResource(ctx, owner, id, tgID); err != nil || !strings.Contains(msg, "更新中") {
		t.Fatal(msg, err)
	}
	job, err := one(a.DB, "SELECT * FROM ts_bot_chat_refresh_jobs WHERE bot_id=? AND chat_id=?", chatRefreshFixtureBotID, chatID)
	if err != nil || str(job["hint_url"]) != "" || integer(job["requested_by"]) != tgID || str(job["state"]) != "pending" {
		t.Fatal(job, err)
	}
}
