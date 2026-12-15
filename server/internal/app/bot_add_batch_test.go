package app

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestBotSubmissionBatchLines(t *testing.T) {
	lines, err := botSubmissionLines(" \r\n@Example_group\r\n\n http://t.me/example_channel \rhttps://t.me/+Private_Invite\n")
	if err != nil || len(lines) != 3 || lines[0] != "@Example_group" || lines[1] != "http://t.me/example_channel" {
		t.Fatal("mixed links, blank lines or CRLF did not parse", lines, err)
	}
	for _, text := range []string{" \r\n", strings.Repeat("@example_group\n", botSubmissionBatchLimit+1)} {
		if _, err := botSubmissionLines(text); err == nil {
			t.Fatal("empty/oversized batch accepted")
		}
	}
	if lines, err := botSubmissionLines(strings.Repeat("@example_group\n", botSubmissionBatchLimit)); err != nil || len(lines) != botSubmissionBatchLimit {
		t.Fatal("the full batch boundary was rejected", lines, err)
	}
}

func TestBotSubmissionBatchReceipt(t *testing.T) {
	icons := iconCatalog("../../..")
	results := []Row{
		botSubmissionItemResult(Row{"id": 23, "status": "approved", "title": "示例 <群组> & 频道", "url": "https://t.me/example_group", "type": "group"}),
		botSubmissionItemResult(Row{"id": 24, "status": "pending", "title": "PRIVATE_CODE https://t.me/+PRIVATE_CODE", "url": "https://t.me/+PRIVATE_CODE", "type": "group"}),
		{"outcome": "existing", "reason": "链接已被封禁"},
		{"outcome": "duplicate", "reason": "与第 1 项链接重复，已跳过。"},
		{"outcome": "failed", "reason": "格式无效"},
	}
	text := botSubmissionBatchReceipt(results, icons, true)
	for _, want := range []string{"批量收录结果", "共 5 项", "已收录 1", "待审核 1", "已存在 1", "重复 1", "失败 1", "#23", "#24", "示例 &lt;群组&gt; &amp; 频道", "私人邀请（链接已隐藏）"} {
		if !strings.Contains(text, want) {
			t.Fatalf("receipt missing %q: %s", want, text)
		}
	}
	if strings.Contains(text, "PRIVATE_CODE") || !strings.Contains(text, "<tg-emoji ") {
		t.Fatal("private invite leaked or custom icons were not used", text)
	}
	fallback := botSubmissionBatchReceipt(results, icons, false)
	if strings.Contains(fallback, "<tg-emoji ") || !strings.Contains(fallback, "待审核") {
		t.Fatal("fallback receipt lost formatting", fallback)
	}
	clean := botBatchDisplayText("备注：https://t.me/+Secret_Invite 以及 tg://join?invite=Other_Invite", 80)
	if strings.Contains(clean, "Secret_Invite") || strings.Contains(clean, "Other_Invite") {
		t.Fatal("review reason leaked a private invitation", clean)
	}
	// Even twenty worst-case error lines fit one Telegram message after HTML
	// entities/custom emoji are parsed (the raw markup can be longer).
	maxResults := []Row{}
	for i := 0; i < botSubmissionBatchLimit; i++ {
		maxResults = append(maxResults, Row{"outcome": "failed", "reason": strings.Repeat("😀", 80)})
	}
	visible := botSubmissionBatchReceipt(maxResults, Row{}, false)
	if len(utf16.Encode([]rune(visible))) > 4096 {
		t.Fatalf("summary exceeds Telegram's UTF-16 limit: %d", len(utf16.Encode([]rune(visible))))
	}
	for i := 1; i <= botSubmissionBatchLimit; i++ {
		if !strings.Contains(visible, fmt.Sprintf("\n%d. ", i)) {
			t.Fatal("summary silently omitted an item", i)
		}
	}
}
