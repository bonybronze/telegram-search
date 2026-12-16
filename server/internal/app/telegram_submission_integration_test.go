package app

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestTelegramSubmitPublicAndPrivateLinks(t *testing.T) {
	// Use a migrated scratch schema rather than depending on the developer's
	// current database version or automatic approval settings.
	a := newCatalogKeywordSearchFixture(t)
	f := &botCommerceFixture{a: a, tgID: 8023456110, botID: 8023456111, nextMessage: 1000}
	a.TelegramCall = f.transport
	username := "fixture_" + randomHex(8)
	code := "Invite_" + randomHex(10)
	publicLink, inviteLink := "https://t.me/"+username, "https://t.me/+"+code
	ctx := context.Background()
	fetches := 0
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		fetches++
		if r.Method != "GET" || r.URL.Host != "t.me" {
			t.Fatal("unexpected preview request")
		}
		var body string
		switch r.URL.String() {
		case publicLink:
			body = `<div class="tgme_page_title">公开开发群</div><div class="tgme_page_extra">30 members</div>`
		case inviteLink:
			body = `<title>Telegram</title>`
		default:
			t.Fatal("unexpected preview URL")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	send := func(id int64, command string) Row {
		t.Helper()
		if err := f.a.handleUpdate(ctx, Row{"message": f.message(id, command)}, Row{"id": f.botID}); err != nil {
			t.Fatal(err)
		}
		return object(f.calls[len(f.calls)-1]["params"])
	}
	if receipt := str(send(21, "/add\n@"+strings.ToUpper(username))["text"]); !strings.Contains(receipt, "标题：<b>公开开发群</b>") ||
		!strings.Contains(receipt, `链接：<a href="`+publicLink+`">`+publicLink+`</a>`) || !strings.Contains(receipt, "我的提交记录") {
		t.Fatal("public submission receipt missing title, canonical link, or next step", receipt)
	}
	public, err := one(a.DB, "SELECT user_id,members FROM ts_submissions WHERE url_hash=?", hash(publicLink))
	if err != nil || integer(public["members"]) != 30 {
		t.Fatal("public submission lost Telegram's member count", err)
	}
	user := integer(public["user_id"])
	if receipt := str(send(22, "/add "+publicLink)["text"]); !strings.Contains(receipt, "请勿重复提交") {
		t.Fatal("alias failed to deduplicate", receipt)
	}
	params := send(23, "/add https://t.me/joinchat/"+code)
	if receipt := str(params["text"]); !strings.Contains(receipt, "标题：<b>Telegram 私人邀请</b>") ||
		!strings.Contains(receipt, "链接：私人邀请链接（已隐藏）") || strings.Contains(receipt, code) || params["reply_parameters"] != nil {
		t.Fatal("private receipt missing or exposed invite")
	}
	if receipt := str(send(24, "/add tg://join?invite="+code)["text"]); !strings.Contains(receipt, "请勿重复提交") || fetches != 2 {
		t.Fatal("private aliases failed to deduplicate before contacting Telegram", receipt, fetches)
	}
	approved, err := one(f.a.DB, "SELECT id,status,type FROM ts_submissions WHERE user_id=? AND url=?", user, inviteLink)
	if err != nil {
		t.Fatal(err)
	}
	assertSubmissionAutoReview(t, a, approved, inviteLink, "other", "approved", user)
	record, err := one(f.a.DB, "SELECT url,status FROM ts_resources WHERE owner_id=? AND url=?", user, inviteLink)
	if err != nil || str(record["status"]) != "published" {
		t.Fatal("approval did not publish the canonical invite URL", err)
	}
}
