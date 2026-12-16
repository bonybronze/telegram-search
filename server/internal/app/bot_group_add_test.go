package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

type groupAddFixture struct {
	a                         *App
	bot, chat, from, metadata Row
	role                      string
	calls                     []Row
	count                     any
}

func newGroupAddFixture(t *testing.T) *groupAddFixture {
	t.Helper()
	f := &groupAddFixture{
		a:    newCatalogKeywordSearchFixture(t),
		bot:  Row{"id": int64(88334455), "username": "GroupAddFixtureBot", "is_bot": true},
		chat: Row{"id": int64(-10088334455), "type": "supergroup", "title": "旧群名", "username": "old_group_add"},
		from: Row{"id": int64(88334456), "first_name": "Group submission fixture"},
		role: "administrator", count: int64(4321),
	}
	f.metadata = catalogMerge(f.chat, Row{
		"title": "当前群组资料 #技术", "username": "Group_Add_Fixture", "description": "真实的群简介 #云端 #中文",
	})
	if _, err := f.a.rememberSecurityGroup(integer(f.bot["id"]), f.chat, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.a.saveGroupSearchPermissions(integer(f.bot["id"]), f.chat, fullGroupBotMember(f.bot, "administrator")); err != nil {
		t.Fatal(err)
	}
	f.a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		t.Errorf("group submission attempted a real/preview HTTP request: %s %s", r.Method, r.URL)
		return nil, fmt.Errorf("unexpected HTTP request")
	})}
	f.a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		f.calls = append(f.calls, Row{"method": method, "params": decode(encode(params))})
		if integer(params["chat_id"]) != integer(f.chat["id"]) {
			t.Fatalf("group submission used another chat: %s %#v", method, params)
		}
		switch method {
		case "getChatMember":
			if integer(params["user_id"]) == integer(f.bot["id"]) {
				return fullGroupBotMember(f.bot, "administrator"), nil
			}
			return Row{"status": f.role}, nil
		case "getChat":
			return f.metadata, nil
		case "getChatMemberCount":
			return Row{"ok": f.count}, nil
		case "sendMessage":
			return Row{"message_id": 901}, nil
		default:
			t.Fatalf("unexpected Telegram method %s", method)
			return nil, nil
		}
	}
	return f
}

func (f *groupAddFixture) message() Row {
	return Row{"chat": f.chat, "from": f.from, "message_id": 123, "message_thread_id": 77, "text": "/add@" + str(f.bot["username"])}
}

func (f *groupAddFixture) push(t *testing.T, message Row, edited bool) {
	t.Helper()
	f.calls = nil
	field := "message"
	if edited {
		field = "edited_message"
	}
	if err := f.a.handleUpdate(context.Background(), Row{field: message}, f.bot); err != nil {
		t.Fatal(err)
	}
}

func (f *groupAddFixture) sent(t *testing.T) Row {
	t.Helper()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if str(f.calls[i]["method"]) == "sendMessage" {
			return object(f.calls[i]["params"])
		}
	}
	t.Fatalf("expected group submission reply, got %v", f.calls)
	return nil
}

func (f *groupAddFixture) methodCount(method string) int {
	count := 0
	for _, call := range f.calls {
		if str(call["method"]) == method {
			count++
		}
	}
	return count
}

func TestBotGroupAddCurrentChatMetadataAndReviewMySQL(t *testing.T) {
	for _, kind := range []string{"group", "supergroup"} {
		for _, auto := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/auto=%t", kind, auto), func(t *testing.T) {
				f := newGroupAddFixture(t)
				f.chat["type"], f.metadata["type"] = kind, kind
				setSubmissionAutoReviewValue(t, f.a, settingSubmissionsAutoApprove, str(auto))
				// Disabling search must not disable this administrative command.
				if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET search_enabled=0 WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"]); err != nil {
					t.Fatal(err)
				}
				f.push(t, f.message(), false)
				sent := f.sent(t)
				if str(sent["parse_mode"]) != "HTML" || !strings.Contains(str(sent["text"]), "<tg-emoji ") ||
					!strings.Contains(str(sent["text"]), "私聊机器人，在「我的 → 我的提交记录」") ||
					integer(object(sent["reply_parameters"])["message_id"]) != 123 ||
					integer(sent["message_thread_id"]) != 77 || sent["reply_markup"] != nil {
					t.Fatal("group receipt lost context or opened private submission UI", sent)
				}
				const link = "https://t.me/group_add_fixture"
				submission, err := one(f.a.DB, "SELECT * FROM ts_submissions WHERE url_hash=?", hash(link))
				if err != nil || submission == nil || str(submission["title"]) != str(f.metadata["title"]) ||
					str(submission["description"]) != str(f.metadata["description"]) || integer(submission["members"]) != 4321 {
					t.Fatal("group submission did not use authoritative metadata and member count", submission, err)
				}
				status := "pending"
				if auto {
					status = "approved"
				}
				user, err := one(f.a.DB, "SELECT id FROM ts_users WHERE telegram_id=?", f.from["id"])
				if err != nil || user == nil {
					t.Fatal("submission not associated with the requesting Telegram user", err)
				}
				resourceID := assertSubmissionAutoReview(t, f.a, submission, link, "group", status, integer(user["id"]))
				if auto {
					resource, err := one(f.a.DB, "SELECT members,tags FROM ts_resources WHERE id=?", resourceID)
					if err != nil || integer(resource["members"]) != 4321 || !strings.Contains(str(resource["tags"]), "云端") {
						t.Fatal("approved group lost its count or extracted tags", resource, err)
					}
				}
				for _, table := range []string{"bot_sessions", "bot_chat_views", "bot_commerce_sessions"} {
					if n, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_"+table); err != nil || n != 0 {
						t.Fatal("group add opened search or personal state", table, n, err)
					}
				}
				// A repeated /add reports the existing state without counting or
				// inserting again, even when the first request is still pending.
				f.push(t, f.message(), false)
				if !strings.Contains(str(f.sent(t)["text"]), "已") || f.methodCount("getChatMemberCount") != 0 {
					t.Fatal("duplicate group submission was not handled before count retrieval", f.calls)
				}
				if n, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions"); err != nil || n != 1 {
					t.Fatal("duplicate command created another application", n, err)
				}
			})
		}
	}
}

func TestBotGroupAddPrivateInviteAndMissingLinkMySQL(t *testing.T) {
	for _, invite := range []bool{true, false} {
		t.Run(fmt.Sprintf("invite=%t", invite), func(t *testing.T) {
			f := newGroupAddFixture(t)
			delete(f.metadata, "username")
			if invite {
				f.metadata["invite_link"] = "https://t.me/+GroupAdd_Private"
			}
			setSubmissionAutoReviewValue(t, f.a, settingSubmissionsAutoApprove, "0")
			f.push(t, f.message(), false)
			sent := f.sent(t)
			var wantResources int64
			if invite {
				wantResources = 1
				submission, err := one(f.a.DB, "SELECT * FROM ts_submissions")
				if err != nil || submission == nil || str(submission["status"]) != "approved" || integer(submission["members"]) != 4321 {
					t.Fatal("private group was not approved with its member count", submission, err)
				}
				assertCatalogMembers(t, rowForInvite(t, f.a, integer(submission["resource_id"])), 4321)
				if str(submission["url"]) != "https://t.me/+GroupAdd_Private" ||
					!strings.Contains(str(sent["text"]), "私人邀请链接（已隐藏）") ||
					strings.Contains(encode(sent), "GroupAdd_Private") || sent["reply_parameters"] != nil ||
					integer(sent["message_thread_id"]) != 77 {
					t.Fatal("private invitation leaked into the receipt or was lost in storage", sent)
				}
			} else {
				if !strings.Contains(str(sent["text"]), "没有可读取") || f.methodCount("getChatMemberCount") != 0 {
					t.Fatal("missing link did not produce an actionable refusal", f.calls)
				}
				if n, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions"); err != nil || n != 0 {
					t.Fatal("group without a usable link was submitted", n, err)
				}
			}
			if n, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_resources"); err != nil || n != wantResources {
				t.Fatal("unexpected publication count", n, err)
			}
		})
	}
}

func TestBotGroupAddRolesAndUntrustedMessagesMySQL(t *testing.T) {
	for _, tc := range []struct {
		name, role string
		inviter    bool
		allowed    bool
	}{
		{"member", "member", false, false},
		{"current_inviter", "member", true, true},
		{"departed_inviter", "left", true, false},
		{"owner", "creator", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGroupAddFixture(t)
			f.role = tc.role
			if tc.inviter {
				if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET inviter_id=? WHERE bot_id=? AND chat_id=?", f.from["id"], f.bot["id"], f.chat["id"]); err != nil {
					t.Fatal(err)
				}
			}
			f.push(t, f.message(), false)
			n, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
			if err != nil || (n == 1) != tc.allowed {
				t.Fatal("group submission ignored live role or inviter presence", n, err)
			}
			if !tc.allowed && (f.methodCount("getChat") != 0 || !strings.Contains(str(f.sent(t)["text"]), "管理员")) {
				t.Fatal("unauthorized actor reached metadata or received no explanation", f.calls)
			}
		})
	}
	f := newGroupAddFixture(t)
	for _, tc := range []struct {
		name   string
		extra  Row
		edited bool
	}{
		{"other_bot", Row{"text": "/add@AnotherFixtureBot"}, false},
		{"forward", Row{"forward_origin": Row{"type": "user"}}, false},
		{"legacy_forward", Row{"forward_date": 123}, false},
		{"via_bot", Row{"via_bot": Row{"id": 99}}, false},
		{"edited", nil, true},
		{"anonymous", Row{"sender_chat": f.chat}, false},
		{"bot_sender", Row{"from": Row{"id": 99, "is_bot": true}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.push(t, catalogMerge(f.message(), tc.extra), tc.edited)
			if len(f.calls) != 0 {
				t.Fatal("untrusted group command performed a Telegram operation", f.calls)
			}
		})
	}
	if n, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions"); err != nil || n != 0 {
		t.Fatal("untrusted commands created an application", n, err)
	}
}

func TestBotGroupAddPolicyAndResourceRefusalsMySQL(t *testing.T) {
	for _, refusal := range []string{"blocked_link", "blocked_user", "disabled_user", "submissions_off", "supplied_link"} {
		t.Run(refusal, func(t *testing.T) {
			f := newGroupAddFixture(t)
			message := f.message()
			want, metadata := "", false
			switch refusal {
			case "blocked_link":
				seedCatalogKeywordResource(t, f.a, Row{
					"url": "https://t.me/group_add_fixture", "url_hash": hash("https://t.me/group_add_fixture"),
					"type": "group", "title": "Blocked fixture", "status": "blocked", "status_reason": "垃圾信息",
				}, false)
				want, metadata = "被封禁", true
			case "blocked_user", "disabled_user":
				user, err := f.a.telegramUser(f.from)
				if err != nil {
					t.Fatal(err)
				}
				change := "submission_allowed=0,submission_note='fixture ban'"
				want = "禁止提交"
				if refusal == "disabled_user" {
					change, want = "status=0", "停用"
				}
				if _, err := f.a.DB.Exec("UPDATE ts_users SET "+change+" WHERE id=?", user["id"]); err != nil {
					t.Fatal(err)
				}
			case "submissions_off":
				setSubmissionAutoReviewValue(t, f.a, "submissions_enabled", "0")
				want = "暂未开放"
			case "supplied_link":
				message["text"] = "/add https://t.me/+MustNotSubmit"
				want = "无需附加链接"
			}
			f.push(t, message, false)
			if !strings.Contains(str(f.sent(t)["text"]), want) || (f.methodCount("getChat") > 0) != metadata || f.methodCount("getChatMemberCount") != 0 {
				t.Fatal("submission refusal did not preserve policy or avoid metadata requests", refusal, f.calls)
			}
			if n, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions"); err != nil || n != 0 {
				t.Fatal("refused group command created an application", n, err)
			}
		})
	}
}
