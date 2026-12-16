package app

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func assertCatalogMembers(t *testing.T, row Row, want int64) {
	t.Helper()
	members, ok := row["members"]
	if !ok || want == 0 && members != nil || want != 0 && integer(members) != want {
		t.Fatalf("members = %v (present: %v), want %d (0 means NULL)", members, ok, want)
	}
}

func TestSubmissionTelegramMembersMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	app.Mux = http.NewServeMux()
	app.registerUserCatalog()
	app.registerAdminCatalog()
	user := commerceTestUser(t, app)
	web := newAutoReviewWebSession(t, app, user)
	ctx := context.Background()
	operator, err := catalogInsert(app.DB, "admins", Row{
		"username": "memberreviewer", "display_name": "Member reviewer",
		"password_hash": "", "status": 1, "is_super": 1, "created_at": now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	const groupURL = "https://t.me/member_count_group"
	const channelURL = "https://t.me/member_count_channel"
	const explicitURL = "https://t.me/member_count_explicit"
	const invitationURL = "https://t.me/+MemberCountInvite"
	const botURL = "https://t.me/member_count_fixture_bot"
	const invisibleURL = "https://t.me/member_count_no_preview"
	const mismatchedURL = "https://t.me/member_count_wrong_type"
	const editURL = "https://t.me/member_count_edit"
	const replacementURL = "https://t.me/member_count_replacement"
	const changeTypeURL = "https://t.me/member_count_retype"
	const adminSubmissionURL = "https://t.me/member_count_admin_submit"
	const adminResourceURL = "https://t.me/member_count_admin_create"
	const adminExplicitURL = "https://t.me/member_count_admin_explicit"
	const groupMarkup = `<div class="tgme_page_title">成员人数测试群</div><div class="tgme_page_extra">6 031 members, 97 online</div>`
	const channelMarkup = `<div class="tgme_page_title">订阅人数测试频道</div><div class="tgme_page_extra">8,194 subscribers</div>`
	const botMarkup = `<div class="tgme_page_title">人数测试机器人</div><div class="tgme_page_extra">2,035 monthly users</div>`
	previews := map[string]string{
		groupURL: groupMarkup, channelURL: channelMarkup, explicitURL: channelMarkup,
		invitationURL: groupMarkup, botURL: botMarkup, invisibleURL: "<title>Telegram</title>",
		mismatchedURL: groupMarkup, editURL: groupMarkup, changeTypeURL: groupMarkup,
		replacementURL:     "<title>Telegram</title>",
		adminSubmissionURL: groupMarkup, adminResourceURL: channelMarkup, adminExplicitURL: channelMarkup,
	}
	fetches := 0
	app.HTTP = &http.Client{Transport: commerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		fetches++
		if body, ok := previews[r.URL.String()]; ok && r.Method == http.MethodGet {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		return nil, fmt.Errorf("unexpected preview request: %s %s", r.Method, r.URL)
	})}
	get := func(t *testing.T, table string, id int64) Row {
		t.Helper()
		row, err := catalogRecord(app.DB, table, id, false)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	submit := func(t *testing.T, raw string) Row {
		t.Helper()
		result, err := app.submitTelegram(ctx, user, raw)
		if err != nil {
			t.Fatal(err)
		}
		return get(t, "submissions", integer(result["id"]))
	}
	publish := func(t *testing.T, submission Row, want int64) Row {
		t.Helper()
		before := fetches
		row, err := app.catalogReview(Row{"status": "approved"}, integer(submission["id"]), operator)
		if err != nil {
			t.Fatal(err)
		}
		if fetches != before {
			t.Fatal("manual review should copy verified metadata without contacting Telegram again")
		}
		resource := get(t, "resources", integer(row["resource_id"]))
		assertCatalogMembers(t, resource, want)
		return resource
	}

	t.Run("group count survives pending review and appears in search", func(t *testing.T) {
		row := submit(t, "@Member_Count_Group")
		if str(row["url"]) != groupURL || str(row["type"]) != "group" || str(row["status"]) != "pending" {
			t.Fatalf("unexpected pending submission: %#v", row)
		}
		assertCatalogMembers(t, row, 6031)
		resource := publish(t, row, 6031)
		result := searchCatalogKeywords(t, app, Row{"q": resource["title"], "type": "group"})
		assertCatalogKeywordResultIDs(t, result, integer(resource["id"]))
		assertCatalogMembers(t, rowsOf(result["items"])[0], 6031)
		rendered := app.renderSearch(Row{"id": "test", "revision": 1, "page": 1, "query": resource["title"]}, result)
		if !strings.Contains(str(rendered["text"]), "6 K") {
			t.Fatalf("bot search did not display the count: %s", str(rendered["text"]))
		}
	})

	t.Run("automatic approval publishes channel subscribers", func(t *testing.T) {
		setSubmissionAutoReviewValue(t, app, settingSubmissionsAutoApprove, "1")
		row := submit(t, channelURL)
		if str(row["type"]) != "channel" || str(row["status"]) != "approved" {
			t.Fatalf("unexpected automatic approval: %#v", row)
		}
		assertCatalogMembers(t, row, 8194)
		assertCatalogMembers(t, get(t, "resources", integer(row["resource_id"])), 8194)
	})

	t.Run("private invite publishes with available count", func(t *testing.T) {
		row := submit(t, invitationURL)
		if str(row["type"]) != "group" || str(row["status"]) != "approved" || integer(row["resource_id"]) <= 0 {
			t.Fatalf("private invite was not approved: %#v", row)
		}
		assertCatalogMembers(t, row, 6031)
		assertCatalogMembers(t, get(t, "resources", integer(row["resource_id"])), 6031)
	})

	t.Run("explicit web channel fetches subscribers with automatic approval off", func(t *testing.T) {
		setSubmissionAutoReviewValue(t, app, settingSubmissionsAutoApprove, "0")
		result := autoReviewResult(t, web(Row{
			"url": explicitURL, "type": "channel", "title": "人工填写频道名称", "members": 99999,
		}), http.StatusOK)
		row := get(t, "submissions", integer(result["id"]))
		if str(row["status"]) != "pending" || str(row["title"]) != "人工填写频道名称" {
			t.Fatalf("web submission should retain user title and await approval: %#v", row)
		}
		assertCatalogMembers(t, row, 8194)
		publish(t, row, 8194)
	})

	t.Run("only trusted matching counts are used", func(t *testing.T) {
		row := submit(t, botURL)
		if str(row["type"]) != "bot" {
			t.Fatalf("expected bot submission: %#v", row)
		}
		assertCatalogMembers(t, row, 0)
		for _, link := range []string{invisibleURL, mismatchedURL} {
			result := autoReviewResult(t, web(Row{"url": link, "type": "channel", "title": "手动提交频道", "members": "123456"}), http.StatusOK)
			row = get(t, "submissions", integer(result["id"]))
			assertCatalogMembers(t, row, 0)
			publish(t, row, 0)
		}
	})

	t.Run("pending edits invalidate the count only when identity changes", func(t *testing.T) {
		row := submit(t, editURL)
		id := integer(row["id"])
		row, err = app.catalogSaveSubmission(ctx, Row{"url": "@Member_Count_Edit", "title": "重命名同一群"}, id, operator)
		if err != nil {
			t.Fatal(err)
		}
		assertCatalogMembers(t, row, 6031)
		row, err = app.catalogSaveSubmission(ctx, Row{"url": replacementURL}, id, operator)
		if err != nil {
			t.Fatal(err)
		}
		assertCatalogMembers(t, row, 0)
		publish(t, row, 0)
		row = submit(t, changeTypeURL)
		row, err = app.catalogSaveSubmission(ctx, Row{"type": "channel"}, integer(row["id"]), operator)
		if err != nil {
			t.Fatal(err)
		}
		assertCatalogMembers(t, row, 0)
	})

	t.Run("admin-created submissions and resources use trustworthy counts", func(t *testing.T) {
		token, csrf := randomHex(32), randomHex(24)
		if _, err := cTx(app, func(tx *sql.Tx) (Row, error) {
			return nil, insertSession(tx, "admin", operator, token, csrf)
		}); err != nil {
			t.Fatal(err)
		}
		adminPost := func(path string, body Row) Row {
			t.Helper()
			r := httptest.NewRequest(http.MethodPost, "https://example.com"+path, strings.NewReader(encode(body)))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", "https://example.com")
			r.AddCookie(&http.Cookie{Name: "starindex_admin", Value: token})
			r.Header.Set("X-CSRF-Token", csrf)
			recorder := httptest.NewRecorder()
			app.Handler().ServeHTTP(recorder, r)
			return autoReviewResult(t, recorder, http.StatusOK)
		}
		setSubmissionAutoReviewValue(t, app, settingSubmissionsAutoApprove, "1")
		before := fetches
		result := adminPost("/admin/api/submissions", Row{
			"url": adminSubmissionURL, "title": "管理员代提交", "type": "group", "user_id": user,
		})
		row := get(t, "submissions", integer(result["id"]))
		if str(row["status"]) != "pending" || row["resource_id"] != nil || fetches != before+1 {
			t.Fatalf("admin submission must fetch once and still await manual approval: %#v (fetches=%d)", row, fetches-before)
		}
		assertCatalogMembers(t, row, 6031)
		publish(t, row, 6031)

		result = adminPost("/admin/api/resources", Row{"url": adminResourceURL, "title": "管理员收录频道", "type": "channel"})
		assertCatalogMembers(t, get(t, "resources", integer(result["id"])), 8194)
		if fetches != before+2 {
			t.Fatalf("blank member count should fetch a Telegram preview: %d requests", fetches-before)
		}
		result = adminPost("/admin/api/resources", Row{
			"url": adminExplicitURL, "title": "手填人数频道", "type": "channel", "members": 501,
		})
		assertCatalogMembers(t, get(t, "resources", integer(result["id"])), 501)
		if fetches != before+2 {
			t.Fatalf("explicit member count should skip lookup: %d requests", fetches-before)
		}
	})
}

func TestSubmissionMembersMigrationPreservesExistingRowsMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	ctx := context.Background()
	user := commerceTestUser(t, app)
	id, err := catalogInsert(app.DB, "submissions", Row{
		"user_id": user, "title": "升级前收录", "description": "", "type": "group", "status": "pending",
		"url": "https://t.me/legacy_members", "url_hash": hash("https://t.me/legacy_members"), "created_at": now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = app.DB.Exec("ALTER TABLE ts_submissions DROP COLUMN members"); err != nil {
		t.Fatal(err)
	}
	if _, err = app.DB.Exec("DELETE FROM ts_schema_migrations WHERE version=?", submissionMembersMigration); err != nil {
		t.Fatal(err)
	}
	status, err := readDatabaseUpgradeStatus(ctx, app.DB)
	if err != nil || status.UpToDate || !slices.Equal(status.PendingVersions, []string{submissionMembersMigration}) {
		t.Fatalf("submission members migration not pending: %+v, %v", status, err)
	}
	for i := range 2 {
		if err = app.migrate(ctx, false); err != nil {
			t.Fatal(err)
		}
		row, err := catalogRecord(app.DB, "submissions", id, false)
		if err != nil || str(row["title"]) != "升级前收录" || str(row["status"]) != "pending" {
			t.Fatalf("existing submission lost on migration %d: %#v, %v", i, row, err)
		}
		if i == 0 {
			assertCatalogMembers(t, row, 0)
			if err = catalogUpdate(app.DB, "submissions", id, Row{"members": 258}); err != nil {
				t.Fatal(err)
			}
		} else {
			assertCatalogMembers(t, row, 258)
		}
	}
	status, err = readDatabaseUpgradeStatus(ctx, app.DB)
	if err != nil || !status.UpToDate || status.CurrentVersion != migrationVersions[len(migrationVersions)-1] {
		t.Fatalf("submission members migration did not finish: %+v, %v", status, err)
	}
}
