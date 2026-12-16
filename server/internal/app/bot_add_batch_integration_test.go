package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type botAddBatchFixture struct {
	t          *testing.T
	a          *App
	bot        Row
	from       Row
	chat       Row
	mu         sync.Mutex
	previews   map[string]string
	fetches    map[string]int
	calls      []Row
	nextID     int64
	failResult bool
	fetchHook  func(*http.Request) error
}

func newBotAddBatchFixture(t *testing.T) *botAddBatchFixture {
	t.Helper()
	f := &botAddBatchFixture{
		t: t, a: newCatalogKeywordSearchFixture(t),
		bot:      Row{"id": int64(8134567001), "is_bot": true, "username": "BatchAddFixtureBot"},
		from:     Row{"id": int64(8134567002), "first_name": "批量收录测试"},
		chat:     Row{"id": int64(8134567002), "type": "private"},
		previews: map[string]string{}, fetches: map[string]int{}, nextID: 1000,
	}
	f.a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.fetches[r.URL.String()]++
		if f.fetchHook != nil {
			if err := f.fetchHook(r); err != nil {
				return nil, err
			}
		}
		if body, ok := f.previews[r.URL.String()]; r.Method == http.MethodGet && ok {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
	})}
	f.a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, Row{"method": method, "params": decode(encode(params))})
		switch method {
		case "sendMessage", "editMessageText":
			if f.failResult && strings.Contains(str(params["text"]), "批量收录结果") {
				f.failResult = false
				return nil, &TelegramError{Code: 500, Description: "fixture unavailable"}
			}
			if id := integer(params["message_id"]); id > 0 {
				return Row{"message_id": id}, nil
			}
			f.nextID++
			return Row{"message_id": f.nextID}, nil
		case "deleteMessage":
			return Row{"ok": true}, nil
		default:
			return nil, fmt.Errorf("unexpected batch fixture Telegram method: %s", method)
		}
	}
	return f
}

func (f *botAddBatchFixture) message(id int64, text string) Row {
	return Row{"message_id": id, "chat": f.chat, "from": f.from, "text": text}
}

func (f *botAddBatchFixture) push(ctx context.Context, message Row) error {
	return f.a.handleUpdate(ctx, Row{"message": message}, f.bot)
}

func (f *botAddBatchFixture) run(id int64, text string) {
	f.t.Helper()
	if err := f.push(context.Background(), f.message(id, text)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *botAddBatchFixture) summary() Row {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		params := object(f.calls[i]["params"])
		if strings.Contains(str(params["text"]), "批量收录结果") {
			return params
		}
	}
	f.t.Fatalf("missing batch result message: %#v", f.calls)
	return nil
}

func (f *botAddBatchFixture) preview(link, title, extra string) {
	f.t.Helper()
	f.previews[link] = `<div class="tgme_page_title">` + title + `</div><div class="tgme_page_extra">` + extra + `</div>`
}

func (f *botAddBatchFixture) assertRecord(link, kind, status string) Row {
	f.t.Helper()
	row, err := one(f.a.DB, "SELECT * FROM ts_submissions WHERE url_hash=?", hash(link))
	if err != nil || row == nil || str(row["type"]) != kind || str(row["status"]) != status {
		f.t.Fatalf("unexpected %s submission: %#v (%v)", link, row, err)
	}
	return row
}

func (f *botAddBatchFixture) assertNoSearch() {
	f.t.Helper()
	count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_bot_sessions")
	if err != nil || count != 0 {
		f.t.Fatalf("batch input leaked into search: count=%d (%v)", count, err)
	}
}

func TestBotAddBatchMySQLMixedLinksAndPartialResults(t *testing.T) {
	f := newBotAddBatchFixture(t)
	setSubmissionAutoReviewValue(t, f.a, settingSubmissionsAutoApprove, "1")
	const group = "https://t.me/batch_group001"
	const channel = "https://t.me/batch_channel001"
	const bot = "https://t.me/batch_service_bot"
	const existing = "https://t.me/batch_already001"
	const unavailable = "https://t.me/batch_missing001"
	f.preview(group, "批量 & 开发交流群", "24 members")
	f.preview(channel, "批量测试频道", "51 subscribers")
	f.previews[bot] = `<div class="tgme_page_title">批量测试机器人</div>
		<div class="tgme_page_action"><a href="tg://resolve?domain=batch_service_bot">Start Bot</a></div>`
	seedCatalogKeywordResource(t, f.a, Row{"title": "已收录资源", "url": existing, "url_hash": hash(existing), "type": "group"}, true)

	f.run(11, "/add\r\n @Batch_Group001 \r\n\r\nhttp://t.me/BATCH_CHANNEL001\r\n"+
		bot+"\r\nhttps://telegram.me/BATCH_GROUP001\r\nhttp://t.me/batch_already001\r\n不是链接\r\n"+unavailable)
	groupRow := f.assertRecord(group, "group", "approved")
	channelRow := f.assertRecord(channel, "channel", "approved")
	botRow := f.assertRecord(bot, "bot", "approved")
	text := str(f.summary()["text"])
	for _, want := range []string{"已收录", "已存在", "重复", "失败", "#" + str(groupRow["id"]), "#" + str(channelRow["id"]), "#" + str(botRow["id"])} {
		if !strings.Contains(text, want) {
			t.Fatalf("batch summary missing %q: %s", want, text)
		}
	}
	for _, link := range []string{group, channel, bot, unavailable} {
		if f.fetches[link] != 1 {
			t.Fatalf("unique valid input %s fetched %d times", link, f.fetches[link])
		}
	}
	if len(f.fetches) != 4 || f.fetches[existing] != 0 {
		t.Fatalf("duplicate or invalid input caused a preview: %#v", f.fetches)
	}
	count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
	if err != nil || count != 3 {
		t.Fatalf("partial batch inserted incorrect number of records: %d (%v)", count, err)
	}
	f.assertNoSearch()
}

func TestBotAddBatchMySQLReplyPrivateInvitesRemainHidden(t *testing.T) {
	f := newBotAddBatchFixture(t)
	setSubmissionAutoReviewValue(t, f.a, settingSubmissionsAutoApprove, "1")
	const public = "https://t.me/batch_reply_public"
	const invite = "https://t.me/+Batch_Private001"
	f.preview(public, "批量回复公开群", "12 members")
	f.preview(invite, "批量私人邀请群 Batch_Private001 https://t.me/+Batch_Private001", "18 members")
	f.run(20, "/add")
	f.mu.Lock()
	prompt := object(f.calls[len(f.calls)-1]["params"])
	promptID := f.nextID
	f.mu.Unlock()
	if !boolean(object(prompt["reply_markup"])["force_reply"]) {
		t.Fatal("private /add did not open a ForceReply prompt")
	}
	message := f.message(21, "@batch_reply_public\nhttp://t.me/joinchat/Batch_Private001")
	message["reply_to_message"] = Row{"message_id": promptID, "from": f.bot, "text": prompt["text"]}
	if err := f.push(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	f.assertRecord(public, "group", "approved")
	privateRecord := f.assertRecord(invite, "group", "approved")
	if !strings.Contains(str(privateRecord["title"]), "Batch_Private001") {
		t.Fatal("fixture did not retain the invitation code in its private title")
	}
	params := f.summary()
	text := str(params["text"])
	if !strings.Contains(text, "私人邀请") || !strings.Contains(text, "已收录 2 · 待审核 0") ||
		strings.Contains(text, "Batch_Private001") || params["reply_parameters"] != nil {
		t.Fatalf("batch receipt exposed its private invitation or lost review state: %#v", params)
	}
	removed, err := one(f.a.DB, `SELECT message_id FROM ts_bot_message_cleanup
		WHERE bot_id=? AND chat_id=? AND message_id=?`, f.bot["id"], f.chat["id"], promptID)
	if err != nil || removed == nil {
		t.Fatalf("successful batch did not retire its temporary prompt: %#v (%v)", removed, err)
	}
	f.assertNoSearch()
}

func TestBotAddBatchMySQLSummaryRetryDoesNotRefetchOrReinsert(t *testing.T) {
	f := newBotAddBatchFixture(t)
	const oneLink = "https://t.me/batch_retry_one"
	const twoLink = "https://t.me/batch_retry_two"
	f.preview(oneLink, "批次重试群一", "20 members")
	f.preview(twoLink, "批次重试群二", "21 members")
	message := f.message(31, "/add @batch_retry_one\nhttp://t.me/batch_retry_two")
	f.failResult = true
	err := f.push(context.Background(), message)
	var te *TelegramError
	if !errors.As(err, &te) || te.Code != 500 {
		t.Fatalf("failed summary did not propagate for durable queue retry: %v", err)
	}
	first := str(f.summary()["text"])
	if f.fetches[oneLink] != 1 || f.fetches[twoLink] != 1 {
		t.Fatal("first batch attempt did not process both links")
	}
	before, err := query(f.a.DB, `SELECT line_no,input_hash,user_id,state,result
		FROM ts_bot_submission_batch_items WHERE bot_id=? AND chat_id=? AND message_id=31 ORDER BY line_no`,
		f.bot["id"], f.chat["id"])
	if err != nil || len(before) != 2 {
		t.Fatalf("successful items were not checkpointed before result delivery: %#v (%v)", before, err)
	}
	if err = f.push(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if str(f.summary()["text"]) != first || f.fetches[oneLink] != 1 || f.fetches[twoLink] != 1 {
		t.Fatal("summary replay changed the original outcome or refetched completed items")
	}
	after, err := query(f.a.DB, `SELECT line_no,input_hash,user_id,state,result
		FROM ts_bot_submission_batch_items WHERE bot_id=? AND chat_id=? AND message_id=31 ORDER BY line_no`,
		f.bot["id"], f.chat["id"])
	if err != nil || encode(before) != encode(after) {
		t.Fatalf("result replay changed completed checkpoints: %#v (%v)", after, err)
	}
	count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
	if err != nil || count != 2 {
		t.Fatalf("result replay inserted duplicate submissions: %d (%v)", count, err)
	}
}

func TestBotAddBatchMySQLCancellationResumesOnlyUnfinishedItems(t *testing.T) {
	f := newBotAddBatchFixture(t)
	const first = "https://t.me/batch_resume_first"
	const second = "https://t.me/batch_resume_second"
	const third = "https://t.me/batch_resume_third"
	f.preview(first, "中断恢复群一", "20 members")
	f.preview(second, "中断恢复群二", "21 members")
	f.preview(third, "中断恢复群三", "22 members")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.fetchHook = func(r *http.Request) error {
		if r.URL.String() == second {
			cancel()
			return context.Canceled
		}
		return nil
	}
	message := f.message(32, "/add @batch_resume_first\nhttp://t.me/batch_resume_second\n@batch_resume_third")
	if err := f.push(ctx, message); !errors.Is(err, context.Canceled) {
		t.Fatalf("batch cancellation did not remain retryable: %v", err)
	}
	firstRecord := f.assertRecord(first, "group", "pending")
	checkpoints, err := query(f.a.DB, `SELECT line_no,state,result FROM ts_bot_submission_batch_items
		WHERE bot_id=? AND chat_id=? AND message_id=32 ORDER BY line_no`, f.bot["id"], f.chat["id"])
	if err != nil || len(checkpoints) != 2 || str(checkpoints[0]["state"]) != "done" ||
		str(checkpoints[1]["state"]) != "pending" {
		t.Fatalf("canceled batch lost its committed item or marked an unfinished item complete: %#v (%v)", checkpoints, err)
	}
	count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
	if err != nil || count != 1 || f.fetches[first] != 1 || f.fetches[second] != 1 || f.fetches[third] != 0 {
		t.Fatalf("canceled batch processed past its interruption: count=%d fetches=%#v (%v)", count, f.fetches, err)
	}
	f.fetchHook = nil
	if err := f.push(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	after, err := query(f.a.DB, `SELECT line_no,state,result FROM ts_bot_submission_batch_items
		WHERE bot_id=? AND chat_id=? AND message_id=32 ORDER BY line_no`, f.bot["id"], f.chat["id"])
	if err != nil || len(after) != 3 || str(after[0]["result"]) != str(checkpoints[0]["result"]) {
		t.Fatalf("resuming batch changed its previously committed result: %#v (%v)", after, err)
	}
	for _, item := range after {
		if str(item["state"]) != "done" {
			t.Fatal("resuming batch left an unfinished item", item)
		}
	}
	f.assertRecord(second, "group", "pending")
	f.assertRecord(third, "group", "pending")
	count, err = cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
	if err != nil || count != 3 || f.fetches[first] != 1 || f.fetches[second] != 2 || f.fetches[third] != 1 {
		t.Fatalf("resuming batch refetched a completed item or duplicated its record: count=%d fetches=%#v (%v)", count, f.fetches, err)
	}
	text := str(f.summary()["text"])
	if !strings.Contains(text, "#"+str(firstRecord["id"])) || !strings.Contains(text, "共 3 项") {
		t.Fatal("resumed summary lost its original successful item", text)
	}
	f.assertNoSearch()
}

func TestBotAddBatchMySQLNonTelegramURLsDoNotFetch(t *testing.T) {
	f := newBotAddBatchFixture(t)
	const valid = "https://t.me/batch_safe_group"
	f.preview(valid, "有效群组", "20 members")
	f.run(33, "/add\nhttps://example.com/group\nhttp://127.0.0.1/private\n"+
		"https://t.me.evil.example/group\nhttps://t.me@evil.example/group\n@batch_safe_group")
	f.assertRecord(valid, "group", "pending")
	if len(f.fetches) != 1 || f.fetches[valid] != 1 {
		t.Fatalf("non-Telegram or lookalike URL triggered an outbound fetch: %#v", f.fetches)
	}
	count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
	if err != nil || count != 1 {
		t.Fatalf("non-Telegram input was inserted: count=%d (%v)", count, err)
	}
	text := str(f.summary()["text"])
	if !strings.Contains(text, "失败 4") || !strings.Contains(text, "待审核 1") {
		t.Fatal("invalid URL outcomes were not itemized", text)
	}
	f.assertNoSearch()
}

func TestBotAddBatchMySQLWorkSizeAndSubmissionPolicy(t *testing.T) {
	t.Run("over twenty rejects the whole input before fetching", func(t *testing.T) {
		f := newBotAddBatchFixture(t)
		links := make([]string, 21)
		for i := range links {
			links[i] = fmt.Sprintf("@batch_boundary_%02d", i)
		}
		f.run(41, "/add\n"+strings.Join(links, "\n"))
		if len(f.fetches) != 0 {
			t.Fatal("oversized batch was partially processed")
		}
		count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
		if err != nil || count != 0 {
			t.Fatal("oversized batch was partially inserted", err)
		}
		f.mu.Lock()
		last := object(f.calls[len(f.calls)-1]["params"])
		f.mu.Unlock()
		if !strings.Contains(str(last["text"]), "20") {
			t.Fatal("oversized batch did not explain its per-message size boundary")
		}
	})
	for _, mode := range []string{"disabled", "banned", "submissions closed"} {
		t.Run(mode, func(t *testing.T) {
			f := newBotAddBatchFixture(t)
			user, err := f.a.telegramUser(f.from)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "disabled":
				_, err = f.a.DB.Exec("UPDATE ts_users SET status=0 WHERE id=?", user["id"])
			case "banned":
				_, err = f.a.DB.Exec("UPDATE ts_users SET submission_allowed=0,submission_note='fixture policy' WHERE id=?", user["id"])
			default:
				err = f.a.saveSetting("submissions_enabled", "0")
			}
			if err != nil {
				t.Fatal(err)
			}
			f.run(42, "/add @batch_policy_one\nhttps://t.me/batch_policy_two")
			if len(f.fetches) != 0 {
				t.Fatal("batch preview bypassed the submission/account policy")
			}
			count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
			if err != nil || count != 0 {
				t.Fatal("batch persisted records despite the submission/account policy", err)
			}
			f.assertNoSearch()
		})
	}
	t.Run("twenty mixed inputs ignore old hourly quota", func(t *testing.T) {
		f := newBotAddBatchFixture(t)
		user, err := f.a.telegramUser(f.from)
		if err != nil {
			t.Fatal(err)
		}
		bucket := "submission:" + str(user["id"])
		seedBotInteractionCounter(t, f.a, bucket, 100_000)
		links := make([]string, 20)
		for i := range links {
			name := fmt.Sprintf("batch_twenty_%02d", i)
			link := "https://t.me/" + name
			f.preview(link, fmt.Sprintf("批量收录测试群%d", i), "20 members")
			if i%2 == 0 {
				links[i] = "@" + strings.ToUpper(name)
			} else {
				links[i] = "http://t.me/" + name
			}
		}
		f.run(43, "/add\n"+strings.Join(links, "\n"))
		count, err := cCount(f.a.DB, "SELECT COUNT(*) FROM ts_submissions")
		if err != nil || count != 20 || len(f.fetches) != 20 {
			t.Fatalf("twenty-item batch was blocked by its size or the retired hourly quota: count=%d fetches=%d (%v)", count, len(f.fetches), err)
		}
		row, err := one(f.a.DB, "SELECT hits FROM ts_rate_limits WHERE bucket=?", bucket)
		if err != nil || integer(row["hits"]) != 100_000 {
			t.Fatal("batch changed the website submission quota", row, err)
		}
		if !strings.Contains(str(f.summary()["text"]), "待审核") {
			t.Fatal("default moderation policy did not apply to batch submissions")
		}
	})
}
