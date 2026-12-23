package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestDatabaseUpgrade(t *testing.T) {
	d := installerDatabaseFixture(t)
	ctx := context.Background()
	connection, err := installDB(ctx, d, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = connection.ExecContext(ctx, "CREATE DATABASE `"+d.Name+"`"); err != nil {
		connection.Close()
		t.Fatal(err)
	}
	connection.Close()

	db, err := installDB(ctx, d, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	a := appWithDatabase(installerRoot(t), d.env(), db)
	if err = a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	a.Register()
	handler := a.Handler()
	target := migrationVersions[len(migrationVersions)-1]
	welcomeIndex := slices.Index(migrationVersions, groupWelcomeMigration)
	previous := migrationVersions[welcomeIndex-1]
	pending := migrationVersions[welcomeIndex:]
	for _, version := range pending {
		if _, err = db.Exec("DELETE FROM ts_schema_migrations WHERE version=?", version); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Exec("DROP TABLE ts_installation"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DROP TABLE ts_resource_search_terms,ts_resource_search_state"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO ts_settings(name,value) VALUES('site_name','Upgrade fixture')"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("ALTER TABLE ts_bot_groups ALTER COLUMN message_max_chars SET DEFAULT 0"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO ts_bot_groups(bot_id,chat_id,title,ad_keywords,allow_domains,welcome_enabled,welcome_template,created_at,updated_at) VALUES(1,-42,'Upgrade test','','',0,?,?,?)", "自定义欢迎 {{mention}}", now(), now()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO ts_bot_groups(bot_id,chat_id,title,ad_keywords,allow_domains,message_max_chars,welcome_enabled,welcome_template,created_at,updated_at) VALUES(2,-43,'Custom limit test','','',73,0,'自定义欢迎',?,?)", now(), now()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("ALTER TABLE ts_bot_groups DROP COLUMN search_enabled, DROP COLUMN message_max_lines, DROP COLUMN block_link_buttons, DROP COLUMN block_repeats, DROP COLUMN cleanup_service_messages, DROP COLUMN spam_enabled, DROP COLUMN spam_block_contacts, DROP COLUMN spam_block_checklists, DROP COLUMN spam_block_external_replies, DROP COLUMN spam_keywords, DROP COLUMN last_block_reason, DROP COLUMN last_blocked_at"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE ts_bot_groups SET rights_checked_at=123456,missing_rights='管理欢迎消息'"); err != nil {
		t.Fatal(err)
	}

	csrf := randomHex(24)
	createSession := func(name string, super bool) string {
		t.Helper()
		res, err := db.Exec("INSERT INTO ts_admins(username,password_hash,display_name,is_super,created_at) VALUES(?,'existing-hash',?,?,?)", name, name, super, now())
		if err != nil {
			t.Fatal(err)
		}
		adminID, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		token := randomHex(32)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := insertSession(tx, "admin", adminID, token, csrf); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return token
	}
	superToken := createSession("upgrade_super", true)
	operatorToken := createSession("upgrade_operator", false)

	call := func(method, token, csrf, body string, wantCode int) databaseUpgradeStatus {
		t.Helper()
		req := httptest.NewRequest(method, "/admin/api/database-upgrade", strings.NewReader(body))
		req.Header.Set("X-CSRF-Token", csrf)
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "starindex_admin", Value: token})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != wantCode {
			t.Fatalf("%s returned %d, want %d: %s", method, w.Code, wantCode, w.Body)
		}
		var out struct{ Data databaseUpgradeStatus }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	call("GET", "", "", "", 401)
	call("GET", operatorToken, "", "", 403)
	call("POST", operatorToken, csrf, "{}", 403)
	call("POST", superToken, "", "{}", 403)
	call("POST", superToken, csrf, `{"version":"arbitrary"}`, 422)
	status := call("GET", superToken, "", "", 200)
	if status.CurrentVersion != previous || status.TargetVersion != target || status.UpToDate || status.Running || !slices.Equal(status.PendingVersions, pending) {
		t.Fatalf("unexpected pending migration status: %+v", status)
	}
	if err := a.withMigrationLock(ctx, 0, func(*sql.Conn) error {
		if status := call("GET", superToken, "", "", 200); !status.Running {
			t.Fatal("migration lock was not reported")
		}
		call("POST", superToken, csrf, "{}", 409)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		status = call("POST", superToken, csrf, "{}", 200)
		if status.CurrentVersion != target || status.TargetVersion != target || !status.UpToDate || status.Running || status.PendingVersions == nil || len(status.PendingVersions) != 0 {
			t.Fatalf("unexpected completed migration status: %+v", status)
		}
	}
	var searchCursor int64
	if err := db.QueryRow("SELECT last_resource_id FROM ts_resource_search_state WHERE id=1").Scan(&searchCursor); err != nil || searchCursor != 0 {
		t.Fatalf("upgrade must seed the search checkpoint: %d, %v", searchCursor, err)
	}
	if _, err := db.Exec("UPDATE ts_resource_search_state SET last_resource_id=17 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	var welcomeEnabled, searchReady, searchEnabled bool
	var welcomeTemplate string
	if err := db.QueryRow("SELECT welcome_enabled,welcome_template,search_ready,search_enabled FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42").Scan(&welcomeEnabled, &welcomeTemplate, &searchReady, &searchEnabled); err != nil || !welcomeEnabled || welcomeTemplate != "自定义欢迎 {{mention}}" || searchReady || !searchEnabled {
		t.Fatalf("upgrade should enable group welcome while retaining its customized template: %t, %q, %v", welcomeEnabled, welcomeTemplate, err)
	}
	newRules, err := one(db, "SELECT search_enabled,message_max_lines,block_link_buttons,block_repeats,cleanup_service_messages,rights_checked_at FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42")
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range newRules {
		if key == "search_enabled" {
			if integer(value) != 1 {
				t.Fatalf("new group search setting must default to enabled: %v", value)
			}
			continue
		}
		if integer(value) != 0 {
			t.Fatalf("upgrade must leave new moderation off and expire stale rights: %s=%v", key, value)
		}
	}
	spamRules, err := one(db, "SELECT spam_enabled,spam_block_contacts,spam_block_checklists,spam_block_external_replies,spam_keywords,last_block_reason,last_blocked_at FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"spam_enabled", "spam_block_contacts", "spam_block_checklists", "spam_block_external_replies"} {
		if integer(spamRules[field]) != 1 {
			t.Fatalf("upgrade must enable all spam rules: %s=%v", field, spamRules[field])
		}
	}
	if str(spamRules["spam_keywords"]) != "" || str(spamRules["last_block_reason"]) != "" || integer(spamRules["last_blocked_at"]) != 0 {
		t.Fatal("upgrade must initialize empty spam keywords and diagnostics", spamRules)
	}
	messageLimit, err := one(db, "SELECT message_max_chars FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42")
	if err != nil || integer(messageLimit["message_max_chars"]) != 200 {
		t.Fatal("length migration must backfill the old unlimited default to 200", messageLimit, err)
	}
	messageLimit, err = one(db, "SELECT message_max_chars FROM ts_bot_groups WHERE bot_id=2 AND chat_id=-43")
	if err != nil || integer(messageLimit["message_max_chars"]) != 73 {
		t.Fatal("length migration must preserve explicitly customized limits", messageLimit, err)
	}
	columnDefault, err := one(db, "SELECT COLUMN_DEFAULT AS default_value FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='ts_bot_groups' AND column_name='message_max_chars'")
	if err != nil || str(columnDefault["default_value"]) != "200" {
		t.Fatal("new groups must default to a 200-character limit", columnDefault, err)
	}
	if _, err = a.rememberSecurityGroup(3, Row{"id": -44, "title": "New length default"}, 9); err != nil {
		t.Fatal(err)
	}
	messageLimit, err = one(db, "SELECT message_max_chars FROM ts_bot_groups WHERE bot_id=3 AND chat_id=-44")
	if err != nil || integer(messageLimit["message_max_chars"]) != 200 {
		t.Fatal("newly recorded groups must use the 200-character default", messageLimit, err)
	}
	if _, err = db.Exec("UPDATE ts_bot_groups SET spam_enabled=0,spam_block_contacts=0,spam_block_checklists=0,spam_block_external_replies=0,spam_keywords=?,last_block_reason='关键词：购买账号',last_blocked_at=876543 WHERE bot_id=1 AND chat_id=-42", "招聘代理\n购买账号"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE ts_bot_groups SET search_enabled=0,message_max_chars=0,message_max_lines=3,block_link_buttons=1,block_repeats=1,cleanup_service_messages=1,rights_checked_at=654321 WHERE bot_id=1 AND chat_id=-42"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE ts_bot_groups SET message_max_chars=91 WHERE bot_id=2 AND chat_id=-43"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE ts_bot_groups SET welcome_enabled=0 WHERE bot_id=1 AND chat_id=-42"); err != nil {
		t.Fatal(err)
	}
	if err := a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT last_resource_id FROM ts_resource_search_state WHERE id=1").Scan(&searchCursor); err != nil || searchCursor != 17 {
		t.Fatalf("subsequent migration must retain search progress: %d, %v", searchCursor, err)
	}
	if err := db.QueryRow("SELECT welcome_enabled FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42").Scan(&welcomeEnabled); err != nil || welcomeEnabled {
		t.Fatalf("subsequent migration must retain explicit welcome settings: %t, %v", welcomeEnabled, err)
	}
	newRules, err = one(db, "SELECT search_enabled,message_max_lines,block_link_buttons,block_repeats,cleanup_service_messages,rights_checked_at FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42")
	if err != nil || integer(newRules["search_enabled"]) != 0 || integer(newRules["message_max_lines"]) != 3 || integer(newRules["block_link_buttons"]) != 1 || integer(newRules["block_repeats"]) != 1 || integer(newRules["cleanup_service_messages"]) != 1 || integer(newRules["rights_checked_at"]) != 654321 {
		t.Fatal("repeated upgrade must preserve configured rules and fresh rights", newRules, err)
	}
	messageLimit, err = one(db, "SELECT message_max_chars FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42")
	if err != nil || integer(messageLimit["message_max_chars"]) != 0 {
		t.Fatal("repeated migration must preserve a manually disabled length limit", messageLimit, err)
	}
	messageLimit, err = one(db, "SELECT message_max_chars FROM ts_bot_groups WHERE bot_id=2 AND chat_id=-43")
	if err != nil || integer(messageLimit["message_max_chars"]) != 91 {
		t.Fatal("repeated migration must preserve customized length limits", messageLimit, err)
	}
	spamRules, err = one(db, "SELECT spam_enabled,spam_block_contacts,spam_block_checklists,spam_block_external_replies,spam_keywords,last_block_reason,last_blocked_at FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42")
	if err != nil || integer(spamRules["spam_enabled"]) != 0 || integer(spamRules["spam_block_contacts"]) != 0 || integer(spamRules["spam_block_checklists"]) != 0 || integer(spamRules["spam_block_external_replies"]) != 0 || str(spamRules["spam_keywords"]) != "招聘代理\n购买账号" || str(spamRules["last_block_reason"]) != "关键词：购买账号" || integer(spamRules["last_blocked_at"]) != 876543 {
		t.Fatal("repeated upgrade must preserve spam rules and their diagnostic history", spamRules, err)
	}
	var installRows, auditRows int
	var siteName, passwordHash string
	if err := db.QueryRow("SELECT COUNT(*) FROM ts_installation").Scan(&installRows); err != nil || installRows != 0 {
		t.Fatalf("upgrade should create the missing installation table without claiming installation: %d, %v", installRows, err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM ts_audit_logs l JOIN ts_admins a ON a.id=l.actor_id WHERE l.action='升级数据库' AND l.detail=? AND a.username='upgrade_super'", target).Scan(&auditRows); err != nil || auditRows != 1 {
		t.Fatalf("expected one upgrade audit entry: %d, %v", auditRows, err)
	}
	if err := db.QueryRow("SELECT value FROM ts_settings WHERE name='site_name'").Scan(&siteName); err != nil || siteName != "Upgrade fixture" {
		t.Fatalf("site setting changed: %q, %v", siteName, err)
	}
	if err := db.QueryRow("SELECT password_hash FROM ts_admins WHERE username='upgrade_super'").Scan(&passwordHash); err != nil || passwordHash != "existing-hash" {
		t.Fatalf("admin password changed: %v", err)
	}
}

func TestGroupSpamDefaultsMigration(t *testing.T) {
	d := installerDatabaseFixture(t)
	ctx := context.Background()
	connection, err := installDB(ctx, d, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = connection.ExecContext(ctx, "CREATE DATABASE `"+d.Name+"`"); err != nil {
		connection.Close()
		t.Fatal(err)
	}
	connection.Close()
	db, err := installDB(ctx, d, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	a := appWithDatabase(installerRoot(t), d.env(), db)
	if err = a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}

	// Recreate the existing 026 schema where the four rules defaulted to off.
	if _, err = db.Exec("DELETE FROM ts_schema_migrations WHERE version=?", groupSpamDefaultsMigration); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("ALTER TABLE ts_bot_groups ALTER COLUMN spam_enabled SET DEFAULT 0, ALTER COLUMN spam_block_contacts SET DEFAULT 0, ALTER COLUMN spam_block_checklists SET DEFAULT 0, ALTER COLUMN spam_block_external_replies SET DEFAULT 0"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.rememberSecurityGroup(1, Row{"id": -42, "title": "Existing group"}, 7); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE ts_bot_groups SET spam_keywords='垃圾推广',blocked_count=12,last_block_reason='此前删除',last_blocked_at=123456,search_enabled=0 WHERE bot_id=1 AND chat_id=-42"); err != nil {
		t.Fatal(err)
	}
	if err = a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	assertRules := func(chatID int64, enabled int64) {
		t.Helper()
		group, err := one(db, "SELECT * FROM ts_bot_groups WHERE bot_id=1 AND chat_id=?", chatID)
		if err != nil || group == nil {
			t.Fatal("group missing", err)
		}
		for _, field := range []string{"spam_enabled", "spam_block_contacts", "spam_block_checklists", "spam_block_external_replies"} {
			if integer(group[field]) != enabled {
				t.Fatalf("chat %d: %s=%v, want %d", chatID, field, group[field], enabled)
			}
		}
	}
	assertRules(-42, 1)
	group, err := one(db, "SELECT * FROM ts_bot_groups WHERE bot_id=1 AND chat_id=-42")
	if err != nil || str(group["spam_keywords"]) != "垃圾推广" || integer(group["blocked_count"]) != 12 || str(group["last_block_reason"]) != "此前删除" || integer(group["last_blocked_at"]) != 123456 || integer(group["search_enabled"]) != 0 {
		t.Fatal("spam defaults migration changed unrelated settings or diagnostics", group, err)
	}
	if _, err = a.rememberSecurityGroup(1, Row{"id": -43, "title": "New group"}, 7); err != nil {
		t.Fatal(err)
	}
	assertRules(-43, 1)
	if _, err = db.Exec("UPDATE ts_bot_groups SET spam_enabled=0,spam_block_contacts=0,spam_block_checklists=0,spam_block_external_replies=0 WHERE bot_id=1 AND chat_id=-42"); err != nil {
		t.Fatal(err)
	}
	if err = a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	// Rejoining must retain explicitly disabled rules, just like later upgrades.
	if _, err = a.rememberSecurityGroup(1, Row{"id": -42, "title": "Rejoined group"}, 8); err != nil {
		t.Fatal(err)
	}
	assertRules(-42, 0)
	assertRules(-43, 1)
}
