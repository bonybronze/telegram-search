package app

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestCatalogScaleMigrationRegistered(t *testing.T) {
	count := 0
	for _, version := range migrationVersions {
		if version == catalogScaleMigration {
			count++
		}
	}
	if catalogScaleMigration != "030_catalog_scale" || count != 1 {
		t.Fatalf("catalog scale migration registration: %q count=%d", catalogScaleMigration, count)
	}
}

func TestCatalogScaleMigrationMySQL(t *testing.T) {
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
	// Reproduce an existing installation without touching the development DB.
	if _, err = db.Exec(`ALTER TABLE ts_resources
		DROP INDEX idx_resource_status_id,DROP INDEX idx_resource_status_scope,
		DROP INDEX idx_resource_status_created,DROP INDEX idx_resource_status_featured,
		DROP INDEX idx_resource_featured_id,
		DROP INDEX idx_resource_owner_scope,
		DROP COLUMN is_post`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DROP TABLE ts_catalog_cache,ts_catalog_versions"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DELETE FROM ts_schema_migrations WHERE version=?", catalogScaleMigration); err != nil {
		t.Fatal(err)
	}
	type urlCase struct {
		url  string
		post bool
	}
	urls := []urlCase{
		{"https://t.me/abcd/1", true},
		{"https://t.me/AB_c123/99", true},
		{"https://t.me/" + strings.Repeat("a", 32) + "/999999999999999999999999999", true},
		{"HTTPS://T.ME/abcd/1", true},
		{"https://t.me/abc/1", false},
		{"https://t.me/" + strings.Repeat("a", 33) + "/1", false},
		{"https://t.me/abcd/01", false},
		{"https://t.me/abcd/0", false},
		{"https://t.me/abcd/-1", false},
		{"https://t.me/abcd/1x", false},
		{"https://t.me/abcd/1/2", false},
		{"https://t.me/abcd/1?single", false},
		{"https://t.me/abcd/1#fragment", false},
		{"https://t.me/abcd/1 ", false},
		{"https://t.me/abcd/1\n", true},
		{"https://t.me/+PrivateInvite", false},
		{"https://t.me/c/12345/1", false},
		{"https://telegram.me/abcd/1", false},
		{"http://t.me/abcd/1", false},
		{"https://t.me/ab-c/1", false},
		{"https://t.me/ab你d/1", false},
		{"https://t.mé/abcd/1", false},
		{"https://t.me/abcd/１", false},
		{"https://t.me/abcd", false},
	}
	for _, tc := range urls {
		if _, err = db.Exec(`INSERT INTO ts_resources(title,description,url,url_hash,type,status,created_at,updated_at)
			VALUES('升级前资源','保留原始资料',?,?,'channel','published',?,?)`, tc.url, hash(tc.url), now(), now()); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	row, err := one(db, `SELECT extra AS generated_kind FROM information_schema.columns
		WHERE table_schema=DATABASE() AND table_name='ts_resources' AND column_name='is_post'`)
	if err != nil || str(row["generated_kind"]) != "STORED GENERATED" {
		t.Fatal("post classification must be maintained by MySQL", row, err)
	}
	const oldPostPattern = `^https://t[.]me/[A-Za-z0-9_]{4,32}/[1-9][0-9]*$`
	for _, tc := range urls {
		row, err := one(db, `SELECT title,description,is_post,url REGEXP ? AS old_is_post
			FROM ts_resources WHERE url_hash=?`, oldPostPattern, hash(tc.url))
		if err != nil || boolean(row["is_post"]) != tc.post || boolean(row["old_is_post"]) != tc.post ||
			str(row["title"]) != "升级前资源" || str(row["description"]) != "保留原始资料" {
			t.Fatalf("post URL generated classification %q: row=%v error=%v expected=%t", tc.url, row, err, tc.post)
		}
	}
	// Changing the URL updates the generated scope without a background job.
	if _, err = db.Exec("UPDATE ts_resources SET url='https://t.me/abcd' WHERE url_hash=?", hash(urls[0].url)); err != nil {
		t.Fatal(err)
	}
	row, err = one(db, "SELECT is_post FROM ts_resources WHERE url_hash=?", hash(urls[0].url))
	if err != nil || boolean(row["is_post"]) {
		t.Fatal("generated post scope did not follow URL edits", row, err)
	}
	for name, columns := range map[string]string{
		"idx_resource_status_id":       "status,id",
		"idx_resource_status_scope":    "status,is_post,id",
		"idx_resource_status_created":  "status,created_at,id",
		"idx_resource_status_featured": "status,featured,id",
		"idx_resource_featured_id":     "featured,id",
		"idx_resource_owner_scope":     "owner_id,is_post,id,type",
	} {
		row, err = one(db, `SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index) AS columns_list
			FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='ts_resources' AND index_name=?`, name)
		if err != nil || str(row["columns_list"]) != columns {
			t.Fatal("search composite index definition", name, row, err)
		}
	}
	row, err = one(db, `SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index) AS columns_list
		FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='ts_catalog_cache' AND index_name='PRIMARY'`)
	if err != nil || str(row["columns_list"]) != "cache_key" {
		t.Fatal("a query must retain only its newest shared cache generation", row, err)
	}
	if _, err = db.Exec("UPDATE ts_catalog_versions SET version=9 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO ts_catalog_cache(cache_key,version,payload,expires_at) VALUES(?,9,'{}',?)", hash("cache-fixture"), future(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err = a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	row, err = one(db, "SELECT version FROM ts_catalog_versions WHERE id=1")
	if err != nil || integer(row["version"]) != 9 {
		t.Fatal("repeated migration reset cache generation", row, err)
	}
	if n, err := cCount(db, "SELECT COUNT(*) FROM ts_catalog_cache WHERE version=9"); err != nil || n != 1 {
		t.Fatal("repeated migration removed existing cache records", n, err)
	}
	if n, err := cCount(db, "SELECT COUNT(*) FROM ts_resources"); err != nil || n != int64(len(urls)) {
		t.Fatal("migration changed resource count", n, err)
	}
	if n, err := cCount(db, "SELECT COUNT(*) FROM ts_schema_migrations WHERE version=?", catalogScaleMigration); err != nil || n != 1 {
		t.Fatal("migration was not recorded exactly once", n, err)
	}
}
