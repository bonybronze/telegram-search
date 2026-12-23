package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGroupModerationLineCounts(t *testing.T) {
	for _, tc := range []struct {
		text string
		want int
	}{
		{"", 0}, {"中文😀", 1}, {"一\n二", 2}, {"一\r\n二\r\n三", 3},
		{"一\r二", 2}, {"一\u0085二\u2028三\u2029四", 4}, {"一\n\n", 3},
	} {
		if got := groupMessageLines(tc.text); got != tc.want {
			t.Fatalf("line count %q = %d, want %d", tc.text, got, tc.want)
		}
	}
	message := Row{"caption": "一\r\n二\n三\r四"}
	if got := groupMessageReason(message, Row{"message_max_lines": 3}); got != "消息行数过多（4 行 / 上限 3 行）" {
		t.Fatal("caption line limit did not apply", got)
	}
	if got := groupMessageReason(message, Row{"message_max_lines": 0, "ad_mode": "off"}); got != "" {
		t.Fatal("disabled line limit blocked content", got)
	}
	if got := groupMessageReason(Row{"text": "中😀\n文"}, Row{"message_max_chars": 3, "message_max_lines": 1}); !strings.Contains(got, "4 字 / 上限 3 字") {
		t.Fatal("character count must remain the first violation", got)
	}
	if got := groupMessageReason(Row{"text": strings.Repeat("普通内容", 5)}, Row{"message_max_chars": 10, "ad_mode": "off", "spam_enabled": 0}); !strings.Contains(got, "消息超长") {
		t.Fatal("message length alone should classify an ad even with keyword and ad rules disabled", got)
	}
}

func TestGroupModerationLinkButtons(t *testing.T) {
	for _, tc := range []struct {
		button Row
		want   bool
	}{
		{Row{"text": "打开", "url": "https://example.com"}, true},
		{Row{"text": "打开", "url": "tg://resolve?domain=sample"}, true},
		{Row{"text": "登录", "login_url": Row{"url": "https://example.com/login"}}, true},
		{Row{"text": "应用", "web_app": Row{"url": "https://example.com/app"}}, true},
		{Row{"text": "筛选", "callback_data": "local:action"}, false},
		{Row{"text": "复制", "copy_text": Row{"text": "文字"}}, false},
		{Row{"text": "空", "url": " "}, false},
	} {
		// Incoming Telegram updates use JSON arrays, as they do in production.
		message := decode(encode(Row{"text": "消息", "reply_markup": Row{"inline_keyboard": [][]Row{{tc.button}}}}))
		if got := groupMessageHasLinkButtons(message); got != tc.want {
			t.Fatalf("button %#v link = %t, want %t", tc.button, got, tc.want)
		}
		if got := groupMessageReason(message, Row{"block_link_buttons": 1}); (got == "外链按钮消息") != tc.want {
			t.Fatalf("button %#v moderation = %q", tc.button, got)
		}
		if got := groupMessageReason(message, Row{"block_link_buttons": 0, "ad_mode": "off"}); got != "" {
			t.Fatal("disabled button blocking still matched", got)
		}
	}
}

func TestGroupModerationRuleSwitches(t *testing.T) {
	for _, group := range []Row{{}, {"ad_mode": "off"}, {"cleanup_service_messages": 1}, {"message_max_lines": 0, "block_link_buttons": 0, "block_repeats": 0}} {
		if groupContentModerationEnabled(group) {
			t.Fatal("disabled content rules unexpectedly active", group)
		}
	}
	for _, group := range []Row{{"ad_mode": "strict"}, {"message_max_lines": 3}, {"block_link_buttons": 1}, {"block_repeats": 1}, {"flood_limit": 6}} {
		if !groupContentModerationEnabled(group) {
			t.Fatal("configured content rule not active", group)
		}
	}
	if groupRepeatedText("推\u200b广\r\n  ABC") != groupRepeatedText("推广 abc") {
		t.Fatal("repeat normalization lost whitespace or zero-width equivalence")
	}
}

func TestGroupModerationMySQLIndependentRepeatBlocking(t *testing.T) {
	for _, settings := range []struct {
		name   string
		repeat int
		flood  int
	}{{"independent", 1, 0}, {"existing_flood", 0, 30}} {
		t.Run(settings.name, func(t *testing.T) {
			f := newGroupManagementFixture(t)
			if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET block_repeats=?,flood_limit=? WHERE bot_id=? AND chat_id=?", settings.repeat, settings.flood, f.bot["id"], f.chat["id"]); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, bucket := range []string{
					fmt.Sprintf("group-repeat:%v:%v:%v:%s", f.bot["id"], f.chat["id"], f.from["id"], hash("重复推广 abc")),
					fmt.Sprintf("group-flood:%v:%v:%v", f.bot["id"], f.chat["id"], f.from["id"]),
				} {
					_, _ = f.a.DB.Exec("DELETE FROM ts_rate_limits WHERE bucket=?", bucket)
				}
			})
			for i, text := range []string{"重复推广 ABC", "重复推\u200b广 abc", "重复推广\nabc", "重复推广  abc"} {
				message := catalogMerge(f.message(), Row{"message_id": 6000 + i, "text": text})
				handled, err := f.a.Moderate(context.Background(), message, integer(f.bot["id"]))
				if err != nil || handled != (i == 3) {
					t.Fatalf("message %d handled = %t, err = %v", i+1, handled, err)
				}
			}
			if f.methodCount("deleteMessage") != 1 {
				t.Fatal("only the fourth repeated message should be deleted")
			}
			f.member = Row{"status": "administrator"}
			handled, err := f.a.Moderate(context.Background(), catalogMerge(f.message(), Row{"text": "重复推广 abc"}), integer(f.bot["id"]))
			if err != nil || handled || f.methodCount("deleteMessage") != 1 {
				t.Fatal("administrator repeat message lost its exemption", err)
			}
		})
	}
}

func TestGroupModerationMySQLLineRuleSafety(t *testing.T) {
	for _, variant := range []string{"member", "administrator", "identity_unavailable", "delete_failed"} {
		t.Run(variant, func(t *testing.T) {
			f := newGroupManagementFixture(t)
			if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET message_max_lines=1 WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"]); err != nil {
				t.Fatal(err)
			}
			if variant == "administrator" {
				f.member = Row{"status": "administrator"}
			}
			if variant == "delete_failed" {
				f.deleteFails = true
			}
			if variant == "identity_unavailable" {
				transport := f.a.TelegramCall
				f.a.TelegramCall = func(ctx context.Context, method string, input Row) (Row, error) {
					if method == "getChatMember" && integer(input["user_id"]) == integer(f.from["id"]) {
						return nil, errors.New("fixture identity unavailable")
					}
					return transport(ctx, method, input)
				}
			}
			message := catalogMerge(f.message(), Row{"message_id": 7000, "text": "中文\n推广"})
			handled, err := f.a.Moderate(context.Background(), message, integer(f.bot["id"]))
			if err != nil || handled != (variant != "administrator") {
				t.Fatalf("variant %s handled = %t, err = %v", variant, handled, err)
			}
			wantDelete := 1
			if variant == "administrator" || variant == "identity_unavailable" {
				wantDelete = 0
			}
			if f.methodCount("deleteMessage") != wantDelete || f.methodCount("sendMessage") != 0 {
				t.Fatal("unsafe deletion or unwanted search response")
			}
			if variant == "delete_failed" || variant == "identity_unavailable" {
				group, err := one(f.a.DB, "SELECT last_error FROM ts_bot_groups WHERE bot_id=? AND chat_id=?", f.bot["id"], f.chat["id"])
				if err != nil || !strings.Contains(str(group["last_error"]), "2 行 / 上限 1 行") {
					t.Fatal("line violation diagnostic missing", err)
				}
			}
		})
	}
}

func TestGroupModerationMySQLServiceCleanupPreservesWelcomeAndVerification(t *testing.T) {
	for _, variant := range []string{"disabled", "enabled", "delete_failed"} {
		t.Run(variant, func(t *testing.T) {
			f := newGroupManagementFixture(t)
			enabled := variant != "disabled"
			if _, err := f.a.DB.Exec("UPDATE ts_bot_groups SET cleanup_service_messages=?,join_verify_mode='button',welcome_enabled=1 WHERE bot_id=? AND chat_id=?", enabled, f.bot["id"], f.chat["id"]); err != nil {
				t.Fatal(err)
			}
			f.deleteFails = variant == "delete_failed"
			f.seq++
			message := Row{"chat": f.chat, "message_id": 8000, "new_chat_members": []Row{f.from}, "date": time.Now().Unix(), "_update_id": f.seq}
			handled, err := f.a.GroupServiceMessage(context.Background(), message, integer(f.bot["id"]))
			if err != nil || !handled || f.methodCount("restrictChatMember") != 1 || f.methodCount("sendMessage") != 1 || str(f.row()["state"]) != "pending" {
				t.Fatal("service cleanup interrupted join verification or welcome", err)
			}
			wantDelete := 0
			if enabled {
				wantDelete = 1
			}
			if f.methodCount("deleteMessage") != wantDelete {
				t.Fatal("service cleanup did not follow its setting")
			}
			for _, call := range f.calls {
				if str(call["method"]) == "deleteMessage" && integer(object(call["params"])["message_id"]) != 8000 {
					t.Fatal("cleanup targeted the welcome instead of the join system message")
				}
			}
			if err := f.a.cleanupGroupServiceMessage(context.Background(), Row{"chat": f.chat, "message_id": 9000, "text": "ordinary message"}, integer(f.bot["id"])); err != nil || f.methodCount("deleteMessage") != wantDelete {
				t.Fatal("service cleanup touched an ordinary message", err)
			}
			f.seq++
			left := Row{"chat": f.chat, "message_id": 8001, "left_chat_member": f.from, "_update_id": f.seq}
			handled, err = f.a.GroupServiceMessage(context.Background(), left, integer(f.bot["id"]))
			if err != nil || !handled || str(f.row()["state"]) != "left" || f.methodCount("deleteMessage") != wantDelete*2 {
				t.Fatal("leave state or cleanup did not complete independently", err)
			}
		})
	}
}

func TestGroupModerationMySQLTokenSwitchNeverDeletesWithNewBot(t *testing.T) {
	a := botWorkerTestApp(t)
	// Connection-local shadow tables keep the current production-like settings
	// and credentials completely out of this test. No real token is read or
	// changed; the only HTTP transport below is an in-memory fixture.
	a.DB.SetMaxOpenConns(1)
	a.DB.SetMaxIdleConns(1)
	a.DB.SetConnMaxLifetime(0)
	a.Env = map[string]string{"telegram.token": "222000:fixture-token"}
	for _, statement := range []string{
		"CREATE TEMPORARY TABLE ts_settings (name VARCHAR(100) PRIMARY KEY,value TEXT NOT NULL)",
		"CREATE TEMPORARY TABLE ts_bot_groups (id BIGINT PRIMARY KEY,bot_id BIGINT,chat_id BIGINT,message_max_lines INT,cleanup_service_messages INT,blocked_count INT DEFAULT 0,last_error VARCHAR(255) DEFAULT '')",
		"INSERT INTO ts_bot_groups(id,bot_id,chat_id,message_max_lines,cleanup_service_messages) VALUES(1,111000,-100123,1,1)",
	} {
		if _, err := a.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_, _ = a.DB.Exec("DROP TEMPORARY TABLE IF EXISTS ts_settings,ts_bot_groups")
	}()
	calls := 0
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
	})}
	chat := Row{"id": int64(-100123), "type": "supergroup"}
	service := Row{"chat": chat, "message_id": 501, "left_chat_member": Row{"id": 700}}
	if err := a.cleanupGroupServiceMessage(context.Background(), service, 111000); err != nil {
		t.Fatal(err)
	}
	for _, sender := range []Row{
		{"from": Row{"id": 700}},
		{"sender_chat": Row{"id": int64(-100999)}},
	} {
		message := catalogMerge(sender, Row{"chat": chat, "message_id": 502, "text": "一\n二"})
		if handled, err := a.Moderate(context.Background(), message, 111000); err != nil || !handled {
			t.Fatal("old bot moderation must stop without searching", handled, err)
		}
	}
	group, err := one(a.DB, "SELECT blocked_count FROM ts_bot_groups WHERE id=1")
	if err != nil || integer(group["blocked_count"]) != 0 || calls != 0 {
		t.Fatalf("old bot event reached the new bot transport: calls=%d, err=%v", calls, err)
	}
	// Prove the mock transport can run when the requested identity matches.
	if _, err := a.telegramForBot(context.Background(), 222000, "getMe", Row{}); err != nil || calls != 1 {
		t.Fatal("current fixture bot identity unexpectedly refused", err)
	}
}
