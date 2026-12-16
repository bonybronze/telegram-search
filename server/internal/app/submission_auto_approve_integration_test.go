package app

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func setSubmissionAutoReviewValue(t *testing.T, a *App, name, value string) {
	t.Helper()
	if _, err := a.DB.Exec("INSERT INTO ts_settings(name,value) VALUES (?,?) ON DUPLICATE KEY UPDATE value=?", name, value, value); err != nil {
		t.Fatal(err)
	}
}

func newAutoReviewWebSession(t *testing.T, a *App, userID int64) func(Row) *httptest.ResponseRecorder {
	t.Helper()
	token, csrf := randomHex(32), randomHex(24)
	if _, err := cTx(a, func(tx *sql.Tx) (Row, error) {
		return nil, insertSession(tx, "user", userID, token, csrf)
	}); err != nil {
		t.Fatal(err)
	}
	return func(body Row) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "https://example.com/user/api/submissions", strings.NewReader(encode(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://example.com")
		r.AddCookie(&http.Cookie{Name: "starindex_user", Value: token})
		r.Header.Set("X-CSRF-Token", csrf)
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
}

func autoReviewResult(t *testing.T, w *httptest.ResponseRecorder, wantStatus int) Row {
	t.Helper()
	if w.Code != wantStatus {
		t.Fatalf("submission HTTP status = %d, want %d: %s", w.Code, wantStatus, w.Body)
	}
	return object(decode(w.Body.String())["data"])
}

func assertSubmissionAutoReview(t *testing.T, a *App, result Row, link, kind, wantStatus string, userID int64) int64 {
	t.Helper()
	id := integer(result["id"])
	if id <= 0 || str(result["status"]) != wantStatus || str(result["type"]) != kind {
		t.Fatalf("incorrect %s response: %#v", link, result)
	}
	submission, err := catalogRecord(a.DB, "submissions", id, false)
	if err != nil {
		t.Fatal(err)
	}
	if str(submission["url"]) != link || str(submission["type"]) != kind || str(submission["status"]) != wantStatus || integer(submission["user_id"]) != userID {
		t.Fatalf("incorrect persisted submission: %#v", submission)
	}
	resourceID := integer(submission["resource_id"])
	if wantStatus == "pending" {
		if resourceID != 0 || submission["reviewed_at"] != nil || submission["reviewer_id"] != nil || str(submission["review_note"]) != "" {
			t.Fatalf("pending request should not have publication or review details: %#v", submission)
		}
		return 0
	}
	reason := "系统自动审核通过"
	if _, invite := telegramInviteURL(link); invite {
		reason = "私人邀请链接免审自动收录"
	}
	if resourceID <= 0 || submission["reviewed_at"] == nil || submission["reviewer_id"] != nil || str(submission["review_note"]) != reason {
		t.Fatalf("bad automatic review attribution: %#v", submission)
	}
	resource, err := catalogRecord(a.DB, "resources", resourceID, false)
	if err != nil {
		t.Fatal(err)
	}
	if str(resource["url"]) != link || str(resource["type"]) != kind || str(resource["status"]) != "published" ||
		str(resource["source"]) != "submission" || integer(resource["owner_id"]) != userID ||
		str(resource["title"]) != str(submission["title"]) {
		t.Fatalf("bad published resource: %#v", resource)
	}
	audit, err := one(a.DB, "SELECT actor_id FROM ts_audit_logs WHERE action='收录自动审核' AND detail LIKE ?", fmt.Sprintf("申请 #%d ·%%", id))
	if err != nil || audit == nil || audit["actor_id"] != nil {
		t.Fatalf("expected system audit record: %v, %v", audit, err)
	}
	return resourceID
}

func TestSubmissionAutoApprovalRulesMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	a.Mux = http.NewServeMux()
	a.registerUserCatalog()
	publishUser := commerceTestUser(t, a)
	reviewUser := commerceTestUser(t, a)
	callPublish := newAutoReviewWebSession(t, a, publishUser)
	callReview := newAutoReviewWebSession(t, a, reviewUser)

	const prefix = "https://t.me/"
	const groupTitle = "自动审核测试学习交流群"
	const channelTitle = "自动审核验证频道"
	const groupMarkup = `<div class="tgme_page_title">` + groupTitle + `</div><div class="tgme_page_extra">18 members</div>`
	const channelMarkup = `<div class="tgme_page_title">` + channelTitle + `</div><div class="tgme_page_extra">24 subscribers</div>`
	previews := map[string]string{
		prefix + "autoreview_default":      groupMarkup,
		prefix + "autoreview_disabled":     groupMarkup,
		prefix + "autoreview_group":        groupMarkup,
		prefix + "autoreview_explicit":     channelMarkup,
		prefix + "autoreview_conflict":     channelMarkup,
		prefix + "autoreview_custom":       channelMarkup,
		prefix + "autoreview_description":  channelMarkup,
		prefix + "autoreview_admin":        groupMarkup,
		prefix + "autoreview_unknown":      `<div class="tgme_page_title">类型待辨别</div>`,
		prefix + "autoreview_unavailable":  `<title>Telegram</title>`,
		prefix + "autoreview_manual_empty": `<title>Telegram</title>`,
		prefix + "+AutoReview_Private":     strings.ReplaceAll(groupMarkup, groupTitle, "筷子监听技术交流群"),
		prefix + "+AutoReview_Off":         channelMarkup,
		prefix + "+AutoReview_Empty":       `<title>Telegram</title>`,
		prefix + "+AutoReview_Admin":       groupMarkup,
		prefix + "autoreview_media/9?embed=1&mode=tme": `<div class="tgme_widget_message" data-post="autoreview_media/9">
			<div class="tgme_widget_message_video_player"></div>
			<div class="tgme_widget_message_text">自动审核视频</div></div>`,
	}
	var fetches atomic.Int64
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		fetches.Add(1)
		if markup, ok := previews[r.URL.String()]; r.Method == http.MethodGet && ok {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(markup))}, nil
		}
		t.Errorf("unexpected preview request: %s %s", r.Method, r.URL)
		return nil, fmt.Errorf("unexpected preview request")
	})}

	defaultLink := prefix + "autoreview_default"
	backlog := autoReviewResult(t, callPublish(Row{"url": defaultLink}), http.StatusOK)
	assertSubmissionAutoReview(t, a, backlog, defaultLink, "group", "pending", publishUser)
	setSubmissionAutoReviewValue(t, a, "submissions_auto_approve", "1")

	t.Run("confirmed resources publish and are searchable", func(t *testing.T) {
		link := prefix + "autoreview_group"
		result := autoReviewResult(t, callPublish(Row{"url": "@AutoReview_Group", "type": "auto"}), http.StatusOK)
		resourceID := assertSubmissionAutoReview(t, a, result, link, "group", "approved", publishUser)
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, a, Row{"q": groupTitle, "type": "group"}), resourceID)
		cases := []struct {
			link, typ, title string
		}{
			{prefix + "autoreview_explicit", "channel", channelTitle},
			{prefix + "autoreview_media/9", "video", ""},
		}
		for _, tc := range cases {
			input := Row{"url": tc.link, "title": tc.title}
			if tc.title != "" {
				input["type"] = tc.typ
			}
			result = autoReviewResult(t, callPublish(input), http.StatusOK)
			assertSubmissionAutoReview(t, a, result, tc.link, tc.typ, "approved", publishUser)
		}
		before := fetches.Load()
		autoReviewResult(t, callPublish(Row{"url": link, "type": "auto"}), http.StatusConflict)
		if fetches.Load() != before {
			t.Fatal("duplicate publication triggered another preview request")
		}
	})

	t.Run("private invitations publish with trusted metadata under either setting", func(t *testing.T) {
		link := prefix + "+AutoReview_Private"
		row := autoReviewResult(t, callPublish(Row{"url": link}), http.StatusOK)
		id := assertSubmissionAutoReview(t, a, row, link, "group", "approved", publishUser)
		assertCatalogMembers(t, rowForInvite(t, a, id), 18)
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, a, Row{"q": "监听", "type": "group"}), id)

		setSubmissionAutoReviewValue(t, a, settingSubmissionsAutoApprove, "0")
		defer setSubmissionAutoReviewValue(t, a, settingSubmissionsAutoApprove, "1")
		link = prefix + "+AutoReview_Off"
		row = autoReviewResult(t, callPublish(Row{"url": "tg://join?invite=AutoReview_Off", "type": "other",
			"title": "伪造标题", "description": "伪造简介", "members": 99999}), http.StatusOK)
		id = assertSubmissionAutoReview(t, a, row, link, "channel", "approved", publishUser)
		resource := rowForInvite(t, a, id)
		assertCatalogMembers(t, resource, 24)
		if str(resource["title"]) != channelTitle || str(resource["description"]) != "" {
			t.Fatal("submitted fields replaced trusted preview", resource)
		}
		before := fetches.Load()
		autoReviewResult(t, callPublish(Row{"url": prefix + "joinchat/AutoReview_Off"}), http.StatusConflict)
		if fetches.Load() != before {
			t.Fatal("private alias was fetched again")
		}
		link = prefix + "+AutoReview_Empty"
		row = autoReviewResult(t, callPublish(Row{"url": link, "type": "group", "title": "伪造标题", "description": "伪造简介"}), http.StatusOK)
		id = assertSubmissionAutoReview(t, a, row, link, "other", "approved", publishUser)
		resource = rowForInvite(t, a, id)
		if str(resource["title"]) != "Telegram 私人邀请" || str(resource["description"]) != "" {
			t.Fatal("manual fields published without a preview", resource)
		}
	})

	t.Run("custom, unverified and website submissions await review", func(t *testing.T) {
		cases := []struct {
			link, kind string
			fields     Row
		}{
			{prefix + "autoreview_unknown", "other", Row{}},
			{prefix + "autoreview_unavailable", "other", Row{"title": "Telegram 无法确认的链接"}},
			{prefix + "autoreview_conflict", "group", Row{"title": channelTitle, "type": "group"}},
			{prefix + "autoreview_custom", "channel", Row{"title": "用户自写的标题", "type": "channel"}},
			{prefix + "autoreview_description", "channel", Row{"title": channelTitle, "description": "用户自写的简介", "type": "channel"}},
			{prefix + "autoreview_manual_empty", "channel", Row{"title": "人工记录失效频道", "type": "channel"}},
			{prefix + "autoreview_other", "other", Row{"title": "明确手工归为其他", "type": "other"}},
			{"https://example.com/auto-review-website", "website", Row{"title": "测试网站", "type": "website"}},
		}
		for _, tc := range cases {
			result := autoReviewResult(t, callReview(catalogMerge(Row{"url": tc.link}, tc.fields)), http.StatusOK)
			assertSubmissionAutoReview(t, a, result, tc.link, tc.kind, "pending", reviewUser)
		}
		admin, err := catalogInsert(a.DB, "admins", Row{"username": "reviewoperator", "display_name": "Review Operator", "status": 1, "is_super": 1, "created_at": now(), "password_hash": ""})
		if err != nil {
			t.Fatal(err)
		}
		link := prefix + "autoreview_admin"
		result, err := a.catalogSubmit(context.Background(), reviewUser, Row{"url": link, "title": "后台录入留待审核", "type": "group"}, admin)
		if err != nil {
			t.Fatal(err)
		}
		assertSubmissionAutoReview(t, a, result, link, "group", "pending", reviewUser)
		link = prefix + "+AutoReview_Admin"
		result, err = a.catalogSubmit(context.Background(), reviewUser, Row{"url": link, "title": "后台代录私人邀请", "type": "group"}, admin)
		if err != nil {
			t.Fatal(err)
		}
		assertSubmissionAutoReview(t, a, result, link, "group", "pending", reviewUser)
		assertSubmissionAutoReview(t, a, backlog, defaultLink, "group", "pending", publishUser)
	})

	t.Run("switch off and submission policies take effect", func(t *testing.T) {
		setSubmissionAutoReviewValue(t, a, "submissions_auto_approve", "0")
		link := prefix + "autoreview_disabled"
		result := autoReviewResult(t, callPublish(Row{"url": link}), http.StatusOK)
		assertSubmissionAutoReview(t, a, result, link, "group", "pending", publishUser)

		setSubmissionAutoReviewValue(t, a, "submissions_auto_approve", "1")
		before := fetches.Load()
		setSubmissionAutoReviewValue(t, a, "submissions_enabled", "0")
		autoReviewResult(t, callPublish(Row{"url": prefix + "autoreview_closed"}), http.StatusForbidden)
		autoReviewResult(t, callPublish(Row{"url": prefix + "+AutoReview_Closed"}), http.StatusForbidden)
		setSubmissionAutoReviewValue(t, a, "submissions_enabled", "1")
		if err := catalogUpdate(a.DB, "users", publishUser, Row{"submission_allowed": 0}); err != nil {
			t.Fatal(err)
		}
		autoReviewResult(t, callPublish(Row{"url": prefix + "autoreview_banned"}), http.StatusForbidden)
		autoReviewResult(t, callPublish(Row{"url": prefix + "+AutoReview_Banned"}), http.StatusForbidden)
		for i := 0; i < 10; i++ {
			if err := a.limitCatalogSubmission(publishUser); err != nil {
				break
			}
		}
		if err := catalogUpdate(a.DB, "users", publishUser, Row{"submission_allowed": 1}); err != nil {
			t.Fatal(err)
		}
		autoReviewResult(t, callPublish(Row{"url": prefix + "autoreview_quota"}), http.StatusTooManyRequests)
		autoReviewResult(t, callPublish(Row{"url": prefix + "+AutoReview_Quota"}), http.StatusTooManyRequests)
		if fetches.Load() != before {
			t.Fatal("closed, banned or rate limited requests must not fetch previews")
		}
	})
}

func rowForInvite(t *testing.T, a *App, id int64) Row {
	t.Helper()
	resource, err := catalogRecord(a.DB, "resources", id, false)
	if err != nil {
		t.Fatal(err)
	}
	return resource
}

func TestTelegramAddAutoApprovedReceiptMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	setSubmissionAutoReviewValue(t, a, "submissions_auto_approve", "1")
	const handle = "autoreview_bot"
	const link = "https://t.me/" + handle
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.String() != link {
			return nil, fmt.Errorf("unexpected preview request: %s %s", r.Method, r.URL)
		}
		const markup = `<div class="tgme_page_title">自动审核测试机器人</div>
			<div class="tgme_page_action"><a class="tgme_action_button_new" href="tg://resolve?domain=` + handle + `">Start Bot</a></div>`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(markup))}, nil
	})}
	var receipt Row
	a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		if method != "sendMessage" {
			return nil, fmt.Errorf("unexpected Telegram method: %s", method)
		}
		receipt = params
		return Row{"message_id": 100}, nil
	}
	const telegramUserID = int64(8023456791)
	update := Row{"message": Row{
		"message_id": 41, "text": "/add @" + handle,
		"chat": Row{"id": telegramUserID, "type": "private"},
		"from": Row{"id": telegramUserID, "first_name": "Auto approval fixture"},
	}}
	if err := a.handleUpdate(context.Background(), update, Row{"id": int64(8023456792)}); err != nil {
		t.Fatal(err)
	}
	text := str(receipt["text"])
	if !strings.Contains(text, "自动审核") || !strings.Contains(text, "类型：机器人") || strings.Contains(text, "待审核") {
		t.Fatalf("unexpected auto-approved receipt: %s", text)
	}
	if integer(object(receipt["reply_parameters"])["message_id"]) != 41 {
		t.Fatalf("public submission lost its reply context: %#v", receipt)
	}
	submission, err := one(a.DB, "SELECT id,user_id,type,status FROM ts_submissions WHERE url_hash=?", hash(link))
	if err != nil || submission == nil {
		t.Fatalf("bot did not submit a resource: %#v, %v", submission, err)
	}
	assertSubmissionAutoReview(t, a, submission, link, "bot", "approved", integer(submission["user_id"]))
}

func TestConcurrentAutoApprovedSubmissionMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	a.Mux = http.NewServeMux()
	a.registerUserCatalog()
	setSubmissionAutoReviewValue(t, a, "submissions_auto_approve", "1")
	const link = "https://t.me/autoreview_concurrent"
	const title = "原子自动审核群组"
	const markup = `<div class="tgme_page_title">` + title + `</div><div class="tgme_page_extra">19 members</div>`
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.String() != link {
			return nil, fmt.Errorf("unexpected preview request: %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(markup))}, nil
	})}

	users := []int64{commerceTestUser(t, a), commerceTestUser(t, a)}
	sessions := []func(Row) *httptest.ResponseRecorder{
		newAutoReviewWebSession(t, a, users[0]),
		newAutoReviewWebSession(t, a, users[1]),
	}
	var wg sync.WaitGroup
	ready := make(chan struct{})
	var responses [2]*httptest.ResponseRecorder
	for i, submit := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			responses[i] = submit(Row{"url": link})
		}()
	}
	close(ready)
	wg.Wait()

	successes, duplicates := 0, 0
	var resourceID int64
	for i, w := range responses {
		switch w.Code {
		case http.StatusOK:
			successes++
			result := autoReviewResult(t, w, http.StatusOK)
			resourceID = assertSubmissionAutoReview(t, a, result, link, "group", "approved", users[i])
		case http.StatusConflict, http.StatusUnprocessableEntity:
			if !strings.Contains(w.Body.String(), "链接已存在") {
				t.Fatalf("expected a duplicate message, got %d %s", w.Code, w.Body)
			}
			duplicates++
		default:
			t.Fatalf("unexpected response: %d %s", w.Code, w.Body)
		}
	}
	if successes != 1 || duplicates != 1 {
		t.Fatalf("expected one auto-approved resource and one duplicate: successes=%d duplicates=%d", successes, duplicates)
	}
	for _, table := range []string{"resources", "submissions"} {
		row, err := one(a.DB, "SELECT COUNT(*) AS total FROM ts_"+table+" WHERE url_hash=?", hash(link))
		if err != nil || integer(row["total"]) != 1 {
			t.Fatalf("incorrect publication count in %s: %#v, %v", table, row, err)
		}
	}
	assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, a, Row{"q": title, "type": "group"}), resourceID)
}

func TestAutoApprovalRechecksPolicyAndRollsBackMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	a.Mux = http.NewServeMux()
	a.registerUserCatalog()
	setSubmissionAutoReviewValue(t, a, settingSubmissionsAutoApprove, "1")
	user := commerceTestUser(t, a)
	submit := newAutoReviewWebSession(t, a, user)
	const switched = "https://t.me/autoreview_switch"
	const broken = "https://t.me/autoreview_broken"
	const markup = `<div class="tgme_page_title">原子审核测试频道</div><div class="tgme_page_extra">23 subscribers</div>`
	a.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case switched:
			// Simulate an operator turning off automatic review while the
			// submitted link's preview is in flight.
			if _, err := a.DB.Exec("UPDATE ts_settings SET value='0' WHERE name=?", settingSubmissionsAutoApprove); err != nil {
				return nil, err
			}
		case broken:
		default:
			return nil, fmt.Errorf("unexpected preview request: %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(markup))}, nil
	})}

	result := autoReviewResult(t, submit(Row{"url": switched}), http.StatusOK)
	assertSubmissionAutoReview(t, a, result, switched, "channel", "pending", user)

	setSubmissionAutoReviewValue(t, a, settingSubmissionsAutoApprove, "1")
	// Fail at the final write, after application, resource, and search terms.
	// All of those earlier changes must roll back.
	if _, err := a.DB.Exec(`CREATE TRIGGER reject_auto_approval_audit
		BEFORE INSERT ON ts_audit_logs FOR EACH ROW
		SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture audit failure'`); err != nil {
		t.Fatal(err)
	}
	autoReviewResult(t, submit(Row{"url": broken}), http.StatusInternalServerError)
	for _, table := range []string{"resources", "submissions"} {
		row, err := one(a.DB, "SELECT COUNT(*) AS total FROM ts_"+table+" WHERE url_hash=?", hash(broken))
		if err != nil || integer(row["total"]) != 0 {
			t.Fatalf("an unsuccessful auto-review left a row in %s: %#v, %v", table, row, err)
		}
	}
	audit, err := one(a.DB, "SELECT COUNT(*) AS total FROM ts_audit_logs WHERE action='收录自动审核'")
	if err != nil || integer(audit["total"]) != 0 {
		t.Fatalf("an unsuccessful auto-review left an audit entry: %#v, %v", audit, err)
	}
	terms, err := one(a.DB, "SELECT COUNT(*) AS total FROM ts_resource_search_terms")
	if err != nil || integer(terms["total"]) != 0 {
		t.Fatalf("an unsuccessful auto-review left index terms: %#v, %v", terms, err)
	}
}
