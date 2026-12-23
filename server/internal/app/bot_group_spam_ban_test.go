package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestGroupSpamBanMySQLActionsAndBoundaries(t *testing.T) {
	for _, variant := range []string{
		"success", "edited", "command", "length_command", "contact", "checklist", "external_reply",
		"disabled", "master_off", "length_only", "media_only", "ad_only",
		"administrator", "creator", "anonymous_admin", "sender_channel", "missing_sender", "bot_sender",
		"delete_failed", "self_permission_missing", "self_check_failed", "sender_check_failed",
		"promoted_after_delete", "unknown_sender", "already_banned", "ban_failed", "basic_group",
	} {
		t.Run(variant, func(t *testing.T) {
			a := newCatalogKeywordSearchFixture(t)
			ctx := context.Background()
			const botID, userID, chatID = int64(12345), int64(98765), int64(-100345)
			chat := Row{"id": chatID, "type": "supergroup", "title": "Spam ban fixture"}
			group, err := a.rememberSecurityGroup(botID, chat, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.saveGroupSettings(integer(group["id"]), Row{"spam_enabled": 1, "spam_ban_users": 1, "spam_keywords": "样例垃圾"}, 0, 0); err != nil {
				t.Fatal(err)
			}
			message := Row{"message_id": 51, "chat": chat, "from": Row{"id": userID}, "text": "样例垃圾",
				"reply_to_message": Row{"message_id": 50, "from": Row{"id": userID + 1}, "text": "被引用的正常消息"}}
			wantDelete, wantBan, wantHandled := 1, 0, true
			diagnostic := ""
			switch variant {
			case "success", "edited", "command", "length_command", "basic_group":
				wantBan = 1
				if variant == "edited" {
					message["edit_date"] = 1700000000
				}
				if variant == "command" {
					message["text"] = "/add 样例垃圾"
				}
				if variant == "length_command" {
					message["text"] = "/add " + strings.Repeat("长广告内容", 20)
					wantBan = 0
					_, err = a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=0,spam_keywords='',ad_mode='off',message_max_chars=20 WHERE id=?", group["id"])
				}
				if variant == "basic_group" {
					chat["type"] = "group"
				}
			case "contact", "checklist", "external_reply":
				wantBan = 1
				message["text"] = ""
				switch variant {
				case "contact":
					message["contact"] = Row{"first_name": "普通联系人", "phone_number": "+10000000000"}
				case "checklist":
					message["checklist"] = Row{"title": "每日事项"}
				case "external_reply":
					message["external_reply"] = Row{"chat": Row{"id": -100999}}
				}
			case "disabled":
				_, err = a.DB.Exec("UPDATE ts_bot_groups SET spam_ban_users=0 WHERE id=?", group["id"])
			case "master_off":
				_, err = a.DB.Exec("UPDATE ts_bot_groups SET spam_enabled=0 WHERE id=?", group["id"])
				wantDelete, wantHandled = 0, false
			case "length_only":
				message["text"] = "一条正常但过长的消息"
				_, err = a.DB.Exec("UPDATE ts_bot_groups SET message_max_chars=2 WHERE id=?", group["id"])
			case "media_only":
				message["text"] = ""
				message["photo"] = []Row{{"file_id": "fixture"}}
				_, err = a.DB.Exec("UPDATE ts_bot_groups SET block_media=1 WHERE id=?", group["id"])
			case "ad_only":
				message["text"] = "https://example.com"
				_, err = a.DB.Exec("UPDATE ts_bot_groups SET ad_mode='links' WHERE id=?", group["id"])
			case "administrator", "creator":
				wantDelete, wantHandled = 0, false
			case "anonymous_admin":
				message["sender_chat"] = chat
				wantDelete, wantHandled = 0, false
			case "sender_channel":
				message["sender_chat"] = Row{"id": -100999, "type": "channel"}
				diagnostic = "无法确认个人发送者"
			case "missing_sender":
				delete(message, "from")
				diagnostic = "无法确认个人发送者"
			case "bot_sender":
				object(message["from"])["is_bot"] = true
				diagnostic = "无法确认个人发送者"
			case "delete_failed":
				diagnostic = "删除失败"
			case "self_permission_missing", "self_check_failed":
				diagnostic = "机器人缺少封禁成员权限"
			case "sender_check_failed":
				diagnostic = "无法再次确认发送者身份"
			case "promoted_after_delete":
				diagnostic = "现为群主或管理员"
			case "unknown_sender":
				diagnostic = "身份无法确认"
			case "already_banned":
				diagnostic = "已被封禁"
			case "ban_failed":
				wantBan = 1
				diagnostic = "封禁失败或结果不确定"
			}
			if err != nil {
				t.Fatal(err)
			}
			var calls []Row
			senderChecks := 0
			a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
				calls = append(calls, Row{"method": method, "params": params})
				if integer(params["chat_id"]) != chatID {
					t.Fatal("moderation targeted another chat", params)
				}
				switch method {
				case "getChatMember":
					if integer(params["user_id"]) == botID {
						if variant == "self_check_failed" {
							return nil, errors.New("fixture unavailable")
						}
						return Row{"status": "administrator", "can_restrict_members": variant != "self_permission_missing"}, nil
					}
					if integer(params["user_id"]) != userID {
						t.Fatal("checked a quoted/forwarded author instead of the sender", params)
					}
					senderChecks++
					status := "member"
					if variant == "administrator" || variant == "creator" {
						status = variant
					}
					if senderChecks > 1 {
						switch variant {
						case "sender_check_failed":
							return nil, errors.New("fixture unavailable")
						case "promoted_after_delete":
							status = "administrator"
						case "already_banned":
							status = "kicked"
						case "unknown_sender":
							status = "unknown"
						}
					}
					return Row{"status": status}, nil
				case "deleteMessage":
					if integer(params["message_id"]) != 51 {
						t.Fatal("deleted the quoted message", params)
					}
					if variant == "delete_failed" {
						return nil, errors.New("fixture deletion failed")
					}
					return Row{"ok": true}, nil
				case "banChatMember":
					if integer(params["user_id"]) != userID || integer(params["until_date"]) != 0 || boolean(params["revoke_messages"]) {
						t.Fatal("invalid ban target or policy", params)
					}
					if variant == "ban_failed" {
						return nil, errors.New("fixture uncertain ban response")
					}
					return Row{"ok": true}, nil
				default:
					t.Fatalf("unexpected API call, no replies/search allowed: %s", method)
					return nil, nil
				}
			}
			var handled bool
			if variant == "command" || variant == "length_command" {
				handled, err = a.moderateGroupSpam(ctx, message, botID)
			} else {
				handled, err = a.Moderate(ctx, message, botID)
			}
			if err != nil || handled != wantHandled {
				t.Fatal("unexpected handling result", handled, err)
			}
			deletes, bans, deleteIndex, banIndex := 0, 0, -1, -1
			for i, call := range calls {
				switch str(call["method"]) {
				case "deleteMessage":
					deletes++
					deleteIndex = i
				case "banChatMember":
					bans++
					banIndex = i
				}
			}
			if deletes != wantDelete || bans != wantBan || bans > 0 && deleteIndex >= banIndex {
				t.Fatal("wrong action count/order", calls)
			}
			record, err := one(a.DB, "SELECT blocked_count,last_block_reason,last_error FROM ts_bot_groups WHERE id=?", group["id"])
			if err != nil {
				t.Fatal(err)
			}
			var expectedBlocked int64
			if wantDelete == 1 && variant != "delete_failed" {
				expectedBlocked = 1
			}
			if integer(record["blocked_count"]) != expectedBlocked {
				t.Fatal("deletion counter included failed deletion", record)
			}
			if diagnostic != "" && !strings.Contains(str(record["last_error"]), diagnostic) {
				t.Fatal("missing failure/skip diagnostic", record, diagnostic)
			}
			if diagnostic == "" && str(record["last_error"]) != "" {
				t.Fatal("unexpected error diagnostic", record)
			}
			if strings.Contains(str(record["last_block_reason"]), "已封禁发送者") != (wantBan == 1 && variant != "ban_failed") {
				t.Fatal("ban result reported incorrectly", record)
			}
		})
	}
}

func TestGroupSpamBanPanelConfirmationAndValidation(t *testing.T) {
	a := &App{Root: "../../.."}
	group := Row{"id": 1, "bot_id": 123, "chat_id": -123, "title": "测试群", "spam_enabled": 1, "spam_ban_users": 0}
	for _, page := range []string{"ads", "banconfirm"} {
		view := a.groupPanelView(context.Background(), 123, group, page)
		content := str(view["text"])
		if !strings.Contains(content, "历史消息") || page == "banconfirm" && !strings.Contains(content, "永久封禁") {
			t.Fatal("missing ban side-effect disclosure", page, content)
		}
		found := false
		for _, row := range rowsOfRows(object(view["reply_markup"])["inline_keyboard"]) {
			for _, button := range row {
				data := str(button["callback_data"])
				if len(data) > 64 || str(button["icon_custom_emoji_id"]) == "" {
					t.Fatal("invalid callback length or missing iOS icon", button)
				}
				if data == groupPanelData(-123, "set:spam_ban_users:1") {
					if page != "banconfirm" {
						t.Fatal("enable bypasses visible confirmation page")
					}
					found = true
				}
			}
		}
		if page == "banconfirm" && !found {
			t.Fatal("confirmation action missing")
		}
	}
	for _, value := range []string{"0", "1"} {
		changes, page, err := groupPanelChanges("set:spam_ban_users:" + value)
		if err != nil || page != "ads" || str(changes["spam_ban_users"]) != value {
			t.Fatal("valid explicit ban choice rejected", changes, page, err)
		}
	}
	if _, _, err := groupPanelChanges("set:spam_ban_users:2"); err == nil {
		t.Fatal("invalid ban choice accepted")
	}
	for _, preset := range []string{"preset:strict", "preset:off"} {
		changes, _, err := groupPanelChanges(preset)
		if err != nil || changes["spam_ban_users"] != nil {
			t.Fatal("ordinary presets must not enable/disable permanent bans", changes, err)
		}
	}
}

func TestGroupSpamBanDisableDoesNotRequireUnrelatedCapabilities(t *testing.T) {
	group := Row{"spam_ban_users": 1, "spam_enabled": 1, "join_verify_mode": "emoji", "block_media": 1}
	a := &App{TelegramCall: func(context.Context, string, Row) (Row, error) {
		t.Fatal("disabling bans must not query Telegram")
		return nil, errors.New("unavailable")
	}}
	for _, values := range []Row{
		{"spam_ban_users": 0},
		{"spam_ban_users": 0, "spam_enabled": 1, "join_verify_mode": "emoji", "block_media": 1},
	} {
		if !groupSpamBanOnlyDisable(group, values) {
			t.Fatal("safe disable not recognized", values)
		}
		if err := a.checkGroupCapabilities(context.Background(), group, values); err != nil {
			t.Fatal("disable blocked by unrelated bot capabilities", err)
		}
	}
	for _, values := range []Row{
		{"spam_ban_users": 1},
		{"spam_ban_users": 2},
		{"spam_ban_users": 0, "block_media": 0},
		{"spam_ban_users": 0, "join_verify_mode": "math"},
		{"spam_enabled": 0},
	} {
		if groupSpamBanOnlyDisable(group, values) {
			t.Fatal("other changes must retain their capability checks", values)
		}
	}
}
