package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestTelegramAddReplyMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID, userID = int64(8023456990), int64(8023456991)
	const groupTitle = "回复收录测试交流群"
	const groupMarkup = `<div class="tgme_page_title">` + groupTitle + `</div><div class="tgme_page_extra">24 members</div>`
	previews := map[string]string{
		"https://t.me/reply_add_group":       groupMarkup,
		"https://t.me/reply_add_channel":     `<div class="tgme_page_title">回复收录测试频道</div><div class="tgme_page_extra">51 subscribers</div>`,
		"https://t.me/+ReplyAdd_Invite":      groupMarkup,
		"https://t.me/reply_add_direct":      groupMarkup,
		"https://t.me/reply_add_retry":       groupMarkup,
		"https://t.me/reply_after_no_prompt": groupMarkup,
		"https://t.me/reply_add_over_quota":  groupMarkup,
	}
	fetches := 0
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		fetches++
		if body, ok := previews[r.URL.String()]; r.Method == http.MethodGet && ok {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		return nil, fmt.Errorf("unexpected preview request: %s %s", r.Method, r.URL)
	})}
	var sent Row
	var newestID, inputID int64 = 1000, 10
	bot := Row{"id": botID, "is_bot": true, "username": "ReplyAddFixtureBot"}
	a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		switch method {
		case "sendMessage":
			newestID++
			sent = catalogMerge(params, Row{"message_id": newestID})
			return Row{"message_id": newestID}, nil
		case "deleteMessage":
			return Row{"ok": true}, nil
		case "getChatMember":
			return fullGroupBotMember(bot, "administrator"), nil
		default:
			return nil, fmt.Errorf("unexpected Telegram method: %s", method)
		}
	}
	push := func(text string, reply Row, group bool) {
		t.Helper()
		inputID++
		sent = nil
		chat := Row{"id": userID, "type": "private"}
		if group {
			chat = Row{"id": -userID, "type": "supergroup"}
		}
		m := Row{
			"message_id": inputID, "chat": chat, "text": text,
			"from": Row{"id": userID, "first_name": "Add reply fixture"},
		}
		if reply != nil {
			m["reply_to_message"] = reply
		}
		if err := a.handleUpdate(context.Background(), Row{"message": m}, bot); err != nil {
			t.Fatal(err)
		}
	}
	promptFrom := func(response Row) Row {
		t.Helper()
		markup := object(response["reply_markup"])
		if !boolean(markup["force_reply"]) || strings.TrimSpace(str(markup["input_field_placeholder"])) == "" {
			t.Fatalf("expected a Telegram ForceReply prompt, got %#v", response)
		}
		return Row{"message_id": response["message_id"], "from": bot, "text": response["text"]}
	}
	prompt := func() Row {
		t.Helper()
		push("/add", nil, false)
		return promptFrom(sent)
	}
	assertSubmission := func(link, kind, status string) {
		t.Helper()
		if !strings.Contains(str(sent["text"]), "收录申请") {
			t.Fatalf("expected a submission receipt, got %#v", sent)
		}
		submission, err := one(a.DB, `SELECT s.id,s.user_id,s.type,s.status,u.telegram_id
			FROM ts_submissions s JOIN ts_users u ON s.user_id=u.id WHERE s.url_hash=?`, hash(link))
		if err != nil || submission == nil || integer(submission["telegram_id"]) != userID {
			t.Fatalf("expected a submission for the replying Telegram user, got %#v (err=%v)", submission, err)
		}
		assertSubmissionAutoReview(t, a, submission, link, kind, status, integer(submission["user_id"]))
	}

	t.Run("mention enters moderation with auto approval off", func(t *testing.T) {
		reply := prompt()
		push("@Reply_add_group", reply, false)
		assertSubmission("https://t.me/reply_add_group", "group", "pending")
		if integer(object(sent["reply_parameters"])["message_id"]) != inputID {
			t.Fatalf("receipt did not reference the link message: %#v", sent)
		}
		row, err := one(a.DB, "SELECT message_id FROM ts_bot_message_cleanup WHERE bot_id=? AND chat_id=? AND message_id=?", botID, userID, reply["message_id"])
		if err != nil || row == nil {
			t.Fatalf("temporary prompt should be retired, got %#v (err=%v)", row, err)
		}
	})

	t.Run("confirmed public link and private invite auto approve", func(t *testing.T) {
		setSubmissionAutoReviewValue(t, a, settingSubmissionsAutoApprove, "1")
		reply := prompt()
		reply["text"] = botAddPromptLegacyText
		push("https://t.me/reply_add_channel", reply, false)
		assertSubmission("https://t.me/reply_add_channel", "channel", "approved")
		reply = prompt()
		reply["text"] = botAddPromptLegacyBatchText
		push("t.me/+ReplyAdd_Invite", reply, false)
		assertSubmission("https://t.me/+ReplyAdd_Invite", "group", "approved")
		if sent["reply_parameters"] != nil || strings.Contains(str(sent["text"]), "+ReplyAdd_Invite") {
			t.Fatalf("private invite should not be quoted or repeated in the receipt: %#v", sent)
		}
	})

	t.Run("invalid reply permits retry", func(t *testing.T) {
		reply := prompt()
		before := fetches
		for _, bad := range []string{"", "这不是链接"} {
			push(bad, reply, false)
			if hint := str(sent["text"]); !strings.Contains(hint, "链接") || strings.Contains(hint, "搜索：") || fetches != before {
				t.Fatalf("invalid reply went to search or preview instead of giving a useful hint: %q (fetches=%d)", hint, fetches-before)
			}
			if boolean(object(sent["reply_markup"])["force_reply"]) {
				reply = promptFrom(sent)
			}
		}
		push("@reply_add_retry", reply, false)
		assertSubmission("https://t.me/reply_add_retry", "group", "approved")
	})

	t.Run("stale bot prompt does not send invite to search", func(t *testing.T) {
		old := prompt()
		current := prompt()
		if old["message_id"] == current["message_id"] {
			t.Fatal("requesting another ForceReply must create a new prompt")
		}
		before := fetches
		push("t.me/+StaleReplyAdd_Invite", old, false)
		hint := str(sent["text"])
		if !strings.Contains(hint, "/add") || strings.Contains(hint, "搜索：") || fetches != before {
			t.Fatalf("stale prompt should be rejected without search or preview: %#v", sent)
		}
		search, err := one(a.DB, "SELECT id FROM ts_bot_sessions WHERE query=?", "t.me/+StaleReplyAdd_Invite")
		if err != nil || search != nil {
			t.Fatalf("stale invite leaked into bot search: %#v (err=%v)", search, err)
		}
	})

	t.Run("ordinary messages and other replies do not submit", func(t *testing.T) {
		const link = "https://t.me/reply_after_no_prompt"
		for _, tc := range []struct {
			name  string
			reply func(Row) Row
			group bool
		}{
			{"unquoted message", func(Row) Row { return nil }, false},
			{"wrong bot", func(r Row) Row { return catalogMerge(r, Row{"from": Row{"id": botID + 7, "is_bot": true}}) }, false},
			{"wrong sender kind", func(r Row) Row { return catalogMerge(r, Row{"from": Row{"id": botID, "is_bot": false}}) }, false},
			{"wrong text", func(r Row) Row { return catalogMerge(r, Row{"text": "这是另一条消息"}) }, false},
			{"in a group", func(r Row) Row { return r }, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				before := fetches
				push(link, tc.reply(prompt()), tc.group)
				if fetches != before || strings.Contains(str(sent["text"]), "收录申请") {
					t.Fatalf("non-prompt reply should not be submitted, got %#v", sent)
				}
			})
		}
		before := fetches
		push("/add", nil, true)
		if fetches != before || boolean(object(sent["reply_markup"])["force_reply"]) {
			t.Fatalf("group command unexpectedly opened submission input: %#v", sent)
		}
	})

	t.Run("direct add command still works", func(t *testing.T) {
		push("/add @reply_add_direct", nil, false)
		assertSubmission("https://t.me/reply_add_direct", "group", "approved")
	})

	t.Run("private add ignores the website submission quota", func(t *testing.T) {
		user, err := one(a.DB, "SELECT id FROM ts_users WHERE telegram_id=?", userID)
		if err != nil || user == nil {
			t.Fatalf("missing Telegram user: %v", err)
		}
		bucket := fmt.Sprintf("submission:%d", integer(user["id"]))
		if _, err = a.DB.Exec(`INSERT INTO ts_rate_limits(bucket,hits,expires_at) VALUES(?,99,'2099-01-01 00:00:00')
			ON DUPLICATE KEY UPDATE hits=99,expires_at='2099-01-01 00:00:00'`, bucket); err != nil {
			t.Fatal(err)
		}
		push("/add @reply_add_over_quota", nil, false)
		assertSubmission("https://t.me/reply_add_over_quota", "group", "approved")
		row, err := one(a.DB, "SELECT hits FROM ts_rate_limits WHERE bucket=?", bucket)
		if err != nil || integer(row["hits"]) != 99 {
			t.Fatalf("bot submission consumed the website quota: %#v (%v)", row, err)
		}
	})
}
