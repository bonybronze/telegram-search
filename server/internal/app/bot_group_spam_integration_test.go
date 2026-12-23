package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func groupSpamFixtureRecord(t *testing.T, f *groupManagementFixture) Row {
	t.Helper()
	row, err := one(f.a.DB, "SELECT blocked_count,last_block_reason,last_blocked_at,last_error FROM ts_bot_groups WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"])
	if err != nil || row == nil {
		t.Fatal("spam moderation fixture record unavailable", err)
	}
	return row
}

func assertGroupSpamNoSearch(t *testing.T, f *groupManagementFixture) {
	t.Helper()
	for _, method := range []string{"sendMessage", "sendPhoto", "editMessageText"} {
		if f.methodCount(method) != 0 {
			t.Fatal("spam moderation sent an unwanted response", method)
		}
	}
	for _, table := range []string{"bot_sessions", "bot_verifications"} {
		count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_"+table+" WHERE chat_id=?", f.chat["id"])
		if err != nil || count != 0 {
			t.Fatalf("spam moderation created %s state: count=%d, err=%v", table, count, err)
		}
	}
}

func TestGroupSpamMySQLDeletesCurrentMessageBeforeSearch(t *testing.T) {
	for _, variant := range []string{"keyword_reply", "contact", "checklist", "external_reply"} {
		for _, searchEnabled := range []bool{true, false} {
			name := variant + "_search_" + str(searchEnabled)
			t.Run(name, func(t *testing.T) {
				f := newGroupManagementFixture(t)
				if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=1,spam_block_contacts=1,spam_block_checklists=1,spam_block_external_replies=1,spam_keywords='样例垃圾',search_enabled=? WHERE bot_id=? AND chat_id=?", searchEnabled, f.bot["id"], f.chat["id"]); err != nil {
					t.Fatal(err)
				}
				message := catalogMerge(f.message(), Row{"message_id": 8201, "text": ""})
				switch variant {
				case "keyword_reply":
					message["text"] = "样例垃圾 @sample_agent"
					message["reply_to_message"] = Row{"message_id": 8100, "chat": f.chat, "text": "被引用的原帖"}
				case "contact":
					message["contact"] = Row{"phone_number": "+12025550123", "first_name": "测试联系人"}
				case "checklist":
					message["checklist"] = Row{"title": "测试清单", "tasks": []Row{{"id": 1, "text": "一个测试事项"}}}
				case "external_reply":
					message["text"] = "@sample_agent"
					message["external_reply"] = Row{
						"origin":     Row{"type": "channel", "chat": Row{"id": -100456, "type": "channel", "title": "样例频道"}, "message_id": 8100, "date": 1700000000},
						"chat":       Row{"id": -100456, "type": "channel"},
						"message_id": 8100,
					}
				}
				before := time.Now().Unix()
				f.update(Row{"message": message})
				if f.methodCount("getChatMember") != 1 || f.methodCount("deleteMessage") != 1 {
					t.Fatal("spam must check the sender and delete exactly one current message", f.calls)
				}
				for _, call := range f.calls {
					if str(call["method"]) != "deleteMessage" {
						continue
					}
					params := object(call["params"])
					if integer(params["message_id"]) != 8201 || integer(params["chat_id"]) != integer(f.chat["id"]) {
						t.Fatal("spam moderation targeted the original quote or another chat", params)
					}
				}
				assertGroupSpamNoSearch(t, f)
				record := groupSpamFixtureRecord(t, f)
				if integer(record["blocked_count"]) != 1 || str(record["last_block_reason"]) == "" ||
					integer(record["last_blocked_at"]) < before || str(record["last_error"]) != "" {
					t.Fatal("successful spam deletion did not record its diagnostics", record)
				}
			})
		}
	}
}

func TestGroupSpamMySQLDisabledMasterOverridesStrictOptions(t *testing.T) {
	f := newGroupManagementFixture(t)
	if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=0,spam_block_contacts=1,spam_block_checklists=1,spam_block_external_replies=1,spam_keywords='样例垃圾' WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"]); err != nil {
		t.Fatal(err)
	}
	for _, payload := range []Row{
		{"text": "样例垃圾"},
		{"text": "", "contact": Row{"phone_number": "+12025550123", "first_name": "测试联系人"}},
		{"text": "", "checklist": Row{"title": "测试清单", "tasks": []Row{{"id": 1, "text": "测试事项"}}}},
		{"text": "@sample_agent", "external_reply": Row{"origin": Row{"type": "channel", "chat": Row{"id": -100456, "type": "channel"}, "message_id": 8100}}},
	} {
		handled, err := f.a.Moderate(context.Background(), catalogMerge(f.message(), payload), integer(f.bot["id"]))
		if err != nil || handled || len(f.calls) != 0 {
			t.Fatal("disabled spam master allowed a child rule to run", handled, err)
		}
	}
	record := groupSpamFixtureRecord(t, f)
	if integer(record["blocked_count"]) != 0 || str(record["last_block_reason"]) != "" || integer(record["last_blocked_at"]) != 0 {
		t.Fatal("disabled spam rules changed deletion diagnostics", record)
	}
}

func TestGroupSpamMySQLExemptsAdministratorsAndPrivateChats(t *testing.T) {
	for _, variant := range []string{"administrator", "creator", "anonymous_group_admin", "private", "own_bot"} {
		t.Run(variant, func(t *testing.T) {
			f := newGroupManagementFixture(t)
			if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=1,spam_keywords='样例垃圾' WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"]); err != nil {
				t.Fatal(err)
			}
			message := catalogMerge(f.message(), Row{"text": "样例垃圾"})
			switch variant {
			case "administrator", "creator":
				f.member = Row{"status": variant}
			case "anonymous_group_admin":
				message["sender_chat"] = f.chat
			case "private":
				message["chat"] = Row{"id": f.from["id"], "type": "private"}
			case "own_bot":
				message["from"] = f.bot
			}
			handled, err := f.a.Moderate(context.Background(), message, integer(f.bot["id"]))
			if err != nil || handled || f.methodCount("deleteMessage") != 0 {
				t.Fatal("spam rule lost a sender or private-chat exemption", handled, err)
			}
			record := groupSpamFixtureRecord(t, f)
			if integer(record["blocked_count"]) != 0 || str(record["last_block_reason"]) != "" || integer(record["last_blocked_at"]) != 0 {
				t.Fatal("exempt message changed deletion diagnostics", record)
			}
		})
	}
}

func TestGroupSpamMySQLFailuresStopSearchWithoutRecordingDeletion(t *testing.T) {
	for _, variant := range []string{"identity_unavailable", "delete_failed"} {
		t.Run(variant, func(t *testing.T) {
			f := newGroupManagementFixture(t)
			if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=1,spam_keywords='样例垃圾',blocked_count=7,last_block_reason='此前成功删除',last_blocked_at=1700000000 WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"]); err != nil {
				t.Fatal(err)
			}
			if variant == "identity_unavailable" {
				base := f.a.TelegramCall
				f.a.TelegramCall = func(ctx context.Context, method string, params Row) (Row, error) {
					if method == "getChatMember" && integer(params["user_id"]) == integer(f.from["id"]) {
						f.calls = append(f.calls, Row{"method": method, "params": params})
						return nil, errors.New("fixture member check unavailable")
					}
					return base(ctx, method, params)
				}
			} else {
				f.deleteFails = true
			}
			// Keep the text below the ordinary search length limit, so an
			// accidental fallthrough cannot appear to be a successful deletion.
			f.update(Row{"message": catalogMerge(f.message(), Row{"message_id": 8202, "text": "样例垃圾"})})
			assertGroupSpamNoSearch(t, f)
			wantDelete := 1
			if variant == "identity_unavailable" {
				wantDelete = 0
			}
			if f.methodCount("getChatMember") != 1 || f.methodCount("deleteMessage") != wantDelete {
				t.Fatal("failure path made an unsafe or duplicate deletion attempt", f.calls)
			}
			record := groupSpamFixtureRecord(t, f)
			if integer(record["blocked_count"]) != 7 || str(record["last_block_reason"]) != "此前成功删除" || integer(record["last_blocked_at"]) != 1700000000 {
				t.Fatal("failed moderation overwrote successful-deletion history", record)
			}
			if !strings.Contains(str(record["last_error"]), "不会触发搜索") {
				t.Fatal("failed moderation omitted an actionable diagnostic", record)
			}
		})
	}
}

func TestGroupSpamMySQLEditedMessageIsModeratedWithoutSearch(t *testing.T) {
	f := newGroupManagementFixture(t)
	if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=1,spam_keywords='样例垃圾' WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"]); err != nil {
		t.Fatal(err)
	}
	f.update(Row{"edited_message": catalogMerge(f.message(), Row{
		"message_id": 8203, "text": "样例垃圾", "edit_date": time.Now().Unix(),
		"reply_to_message": Row{"message_id": 8100, "chat": f.chat, "text": "原帖"},
	})})
	if f.methodCount("deleteMessage") != 1 {
		t.Fatal("editing a message bypassed spam moderation", f.calls)
	}
	for _, call := range f.calls {
		if str(call["method"]) == "deleteMessage" && integer(object(call["params"])["message_id"]) != 8203 {
			t.Fatal("edited spam deletion targeted the quote instead of the edited message")
		}
	}
	assertGroupSpamNoSearch(t, f)
}

func TestGroupSpamMySQLDoesNotAttributeQuotedKeywordsToDiscussion(t *testing.T) {
	f := newGroupManagementFixture(t)
	if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=1,spam_keywords='样例垃圾' WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"]); err != nil {
		t.Fatal(err)
	}
	message := catalogMerge(f.message(), Row{
		"text": "请举报这条广告",
		"reply_to_message": Row{
			"message_id": 8100, "chat": f.chat,
			"text": "样例垃圾，联系 @sample_agent",
		},
	})
	handled, err := f.a.Moderate(context.Background(), message, integer(f.bot["id"]))
	if err != nil || handled || len(f.calls) != 0 {
		t.Fatal("ordinary discussion inherited keywords from the quoted author", handled, err)
	}
}

func TestGroupSpamMySQLPreservesReportsAndLocalModeratorMentions(t *testing.T) {
	f := newGroupManagementFixture(t)
	if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=1,search_enabled=0 WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"]); err != nil {
		t.Fatal(err)
	}
	for _, payload := range []Row{
		{"text": "请不要私聊这个出售账号的骗子 @sample_agent"},
		{
			"text": "@sample_admin",
			"reply_to_message": Row{
				"message_id": 8100, "chat": f.chat,
				"text": "低价出售账号，私聊 @sample_agent",
			},
		},
	} {
		f.calls = nil
		f.update(Row{"message": catalogMerge(f.message(), payload)})
		if len(f.calls) != 0 {
			t.Fatal("reporting spam or alerting a local moderator was treated as promotion", f.calls)
		}
		assertGroupSpamNoSearch(t, f)
	}
	record := groupSpamFixtureRecord(t, f)
	if integer(record["blocked_count"]) != 0 || str(record["last_block_reason"]) != "" || integer(record["last_blocked_at"]) != 0 {
		t.Fatal("normal reporting changed deletion diagnostics", record)
	}
}

func TestGroupSpamMySQLCommandsCannotBypassSpamButAdminsStayExempt(t *testing.T) {
	for _, command := range []struct {
		name, text, wantReason string
		edited                 bool
		lengthOnly             bool
	}{
		{name: "update", text: "/update 样例垃圾", wantReason: "样例垃圾"},
		{name: "add", text: "/add 样例垃圾", wantReason: "样例垃圾"},
		{name: "ads", text: "/ads 样例垃圾", wantReason: "样例垃圾"},
		{name: "edited_update", text: "/update 样例垃圾", wantReason: "样例垃圾", edited: true},
		{name: "other_bot_update", text: "/update@other_bot 样例垃圾", wantReason: "样例垃圾"},
		{name: "length_add", text: "/add " + strings.Repeat("超长广告", 8), wantReason: "消息超长", lengthOnly: true},
	} {
		for _, administrator := range []bool{false, true} {
			t.Run(command.name+"_admin_"+str(administrator), func(t *testing.T) {
				f := newGroupManagementFixture(t)
				// A tiny ordinary-content limit would block these commands if the
				// early command guard accidentally used the complete rule set. The
				// length_add case deliberately has no spam keywords/ad rule: length
				// alone must classify it as an ad and stop command dispatch.
				spamEnabled, spamKeywords, messageLimit := 1, "样例垃圾", 1
				if command.lengthOnly {
					spamEnabled, spamKeywords, messageLimit = 0, "", 20
				}
				_, err := f.a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=?,spam_keywords=?,ad_mode='off',message_max_chars=? WHERE bot_id=? AND chat_id=?",
					spamEnabled, spamKeywords, messageLimit, f.bot["id"], f.chat["id"])
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_, _ = f.a.DB.Exec("DELETE FROM ts_bot_transient_messages WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"])
					for _, bucket := range []string{
						"chat-update-trigger:" + str(f.bot["id"]) + ":" + str(f.chat["id"]),
						"group-add:" + str(f.bot["id"]) + ":" + str(f.chat["id"]) + ":" + str(f.from["id"]),
						"group-add-chat:" + str(f.bot["id"]) + ":" + str(f.chat["id"]),
					} {
						_, _ = f.a.DB.Exec("DELETE FROM ts_rate_limits WHERE bucket=?", bucket)
					}
				})
				if administrator {
					f.member = Row{"status": "administrator"}
				}
				message := catalogMerge(f.message(), Row{"message_id": 8300, "text": command.text})
				field := "message"
				if command.edited {
					field = "edited_message"
					message["edit_date"] = time.Now().Unix()
				}
				f.update(Row{field: message})
				record := groupSpamFixtureRecord(t, f)
				if administrator {
					if f.methodCount("deleteMessage") != 0 || integer(record["blocked_count"]) != 0 {
						t.Fatal("administrator command lost its spam exemption", f.calls, record)
					}
					return
				}
				if f.methodCount("getChatMember") != 1 || f.methodCount("deleteMessage") != 1 || integer(record["blocked_count"]) != 1 {
					t.Fatal("command dispatch bypassed spam moderation", f.calls, record)
				}
				if !strings.Contains(str(record["last_block_reason"]), command.wantReason) {
					t.Fatal("command guard did not apply the expected independent moderation rule", record)
				}
				for _, call := range f.calls {
					if str(call["method"]) == "deleteMessage" && integer(object(call["params"])["message_id"]) != 8300 {
						t.Fatal("command spam guard deleted a message other than the command")
					}
				}
				assertGroupSpamNoSearch(t, f)
			})
		}
	}
}
