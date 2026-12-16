package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBotSubmissionReceiptLayout(t *testing.T) {
	icons := iconCatalog("../../..")
	const url = "https://t.me/example_group"
	pending := Row{"id": 23, "title": "示例 & <群组>\n中转站", "url": url, "type": "group", "status": "pending"}
	text := botSubmissionReceipt(pending, false, icons, true)
	fields := []string{
		telegramIconHTML(object(icons["edit"])) + " 标题：<b>示例 &amp; &lt;群组&gt; 中转站</b>",
		telegramIconHTML(object(icons["link"])) + ` 链接：<a href="` + url + `">` + url + `</a>`,
		telegramIconHTML(object(icons["group"])) + " 类型：群组",
		telegramIconHTML(object(icons["clock"])) + " 状态：<b>待审核</b>",
	}
	for _, expected := range []string{
		telegramIconHTML(object(icons["submit"])) + " <b>收录申请</b> <code>#23</code>",
		"\n\n" + strings.Join(fields, "\n") + "\n\n",
		"\n\n" + telegramIconHTML(object(icons["file"])) + " 在「我的 → 我的提交记录」查看进度。",
	} {
		if !strings.Contains(text, expected) {
			t.Fatalf("receipt missing %q: %q", expected, text)
		}
	}
	if strings.Count(text, "<tg-emoji ") != 6 || strings.Contains(text, "<群组>") || strings.Contains(text, "邀请链接") {
		t.Fatalf("incorrect custom icons, escaping or invite content: %q", text)
	}
	approved := botSubmissionReceipt(catalogMerge(pending, Row{"status": "approved", "type": "channel"}), false, icons, true)
	if !strings.Contains(approved, telegramIconHTML(object(icons["check"]))+" 状态：<b>已收录</b>（自动审核通过）") ||
		!strings.Contains(approved, telegramIconHTML(object(icons["channel"]))+" 类型：频道") ||
		!strings.Contains(approved, "查看详情") || strings.Contains(approved, "待审核") {
		t.Fatalf("incorrect approved receipt: %q", approved)
	}
	invite := botSubmissionReceipt(catalogMerge(pending, Row{"url": "https://t.me/+UnlistedInvite"}), true, icons, true)
	if !strings.Contains(invite, "链接：私人邀请链接（已隐藏）") ||
		!strings.Contains(invite, "邀请链接可出现在公开搜索中") ||
		strings.Contains(invite, "UnlistedInvite") || strings.Contains(invite, "<a ") {
		t.Fatalf("incorrect private invitation disclosure: %q", invite)
	}
	private := catalogMerge(pending, Row{"url": "https://t.me/+UnlistedInvite", "status": "approved",
		"title": "示例群 UnlistedInvite https://t.me/+UnlistedInvite"})
	for _, custom := range []bool{true, false} {
		receipt := botSubmissionReceipt(private, true, icons, custom)
		if !strings.Contains(receipt, "已收录") || !strings.Contains(receipt, "查看详情") || !strings.Contains(receipt, "公开搜索") ||
			strings.Contains(receipt, "UnlistedInvite") || strings.Contains(receipt, "审核通过后") || strings.Contains(receipt, "待审核") {
			t.Fatalf("incorrect approved invite receipt: %q", receipt)
		}
	}
}

func TestBotSubmissionReceiptFallback(t *testing.T) {
	a := &App{Root: "../../.."}
	m := Row{"message_id": 42}
	receipt := Row{"id": 23, "title": "示例 & 群组", "url": "https://t.me/example_group", "type": "group", "status": "pending"}
	cases := []struct {
		name      string
		invite    bool
		firstErr  *TelegramError
		wantRetry bool
	}{
		{"public custom emoji unsupported", false, &TelegramError{Code: 400, Description: "Bad Request: invalid custom emoji identifier"}, true},
		{"invite formatting rejected", true, &TelegramError{Code: 400, Description: "Bad Request: can't parse entities: unsupported start tag"}, true},
		{"rate limit", false, &TelegramError{Code: 429, Description: "Too Many Requests"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var payloads []Row
			a.TelegramCall = func(_ context.Context, method string, p Row) (Row, error) {
				if method != "sendMessage" {
					t.Fatalf("unexpected Telegram method: %s", method)
				}
				payloads = append(payloads, p)
				if len(payloads) == 1 {
					return nil, c.firstErr
				}
				return nil, nil
			}
			row := receipt
			if c.invite {
				row = catalogMerge(receipt, Row{"url": "https://t.me/+UnlistedInvite"})
			}
			err := a.botSendSubmissionReceipt(context.Background(), m, 1, 2, row)
			if !c.wantRetry {
				if !errors.Is(err, c.firstErr) || len(payloads) != 1 {
					t.Fatalf("unexpected retry: %d requests, %v", len(payloads), err)
				}
				return
			}
			if err != nil || len(payloads) != 2 {
				t.Fatalf("expected one fallback: %d requests, %v", len(payloads), err)
			}
			if !strings.Contains(str(payloads[0]["text"]), "<tg-emoji ") {
				t.Fatal("initial attempt did not use Telegram iOS Icons")
			}
			p := payloads[1]
			if text := str(p["text"]); strings.Contains(text, "<tg-emoji") || !strings.Contains(text, "👥 类型：群组") || !strings.Contains(text, "标题：<b>示例 &amp; 群组</b>") {
				t.Fatalf("fallback lost formatting or retained custom emoji: %q", text)
			}
			link := `链接：<a href="https://t.me/example_group">https://t.me/example_group</a>`
			if c.invite {
				link = "链接：私人邀请链接（已隐藏）"
			}
			if !strings.Contains(str(p["text"]), link) || strings.Contains(str(p["text"]), "UnlistedInvite") {
				t.Fatalf("fallback changed link visibility: %v", p)
			}
			if str(p["parse_mode"]) != "HTML" || !boolean(object(p["link_preview_options"])["is_disabled"]) {
				t.Fatalf("fallback lost Telegram formatting options: %v", p)
			}
			if c.invite && p["reply_parameters"] != nil || !c.invite && integer(object(p["reply_parameters"])["message_id"]) != 42 {
				t.Fatalf("fallback changed quote policy: %v", p)
			}
		})
	}
}
