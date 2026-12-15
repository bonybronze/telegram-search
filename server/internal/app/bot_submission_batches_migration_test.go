package app

import (
	"context"
	"strings"
	"testing"
)

func TestBotSubmissionBatchesMigrationRegistered(t *testing.T) {
	versions, files := 0, 0
	for _, version := range migrationVersions {
		if version == botSubmissionBatchesMigration {
			versions++
		}
	}
	for _, file := range migrationFiles {
		if file == botSubmissionBatchesMigration+".sql" {
			files++
		}
	}
	if botSubmissionBatchesMigration != "031_bot_submission_batches" || versions != 1 || files != 1 {
		t.Fatalf("batch submission migration registration: %q versions=%d files=%d", botSubmissionBatchesMigration, versions, files)
	}
}

func TestBotSubmissionBatchesMigrationMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	a.TelegramCall = func(context.Context, string, Row) (Row, error) {
		t.Fatal("batch submission migration must not contact Telegram")
		return nil, nil
	}
	ctx := context.Background()
	table, err := one(a.DB, `SELECT ENGINE AS engine FROM information_schema.tables
		WHERE table_schema=DATABASE() AND table_name='ts_bot_submission_batch_items'`)
	if err != nil || str(table["engine"]) != "InnoDB" {
		t.Fatal("fresh installation did not create the durable batch table", table, err)
	}
	// Roll back only the new table in this disposable schema to reproduce an
	// existing installation. All original user and resource rows must survive.
	user := commerceTestUser(t, a)
	resource := seedCatalogKeywordResource(t, a, Row{"title": "批次迁移前的资源"}, true)
	if _, err = a.DB.Exec("DROP TABLE ts_bot_submission_batch_items"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.DB.Exec("DELETE FROM ts_schema_migrations WHERE version=?", botSubmissionBatchesMigration); err != nil {
		t.Fatal(err)
	}
	if err = a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		table string
		id    int64
	}{{"users", user}, {"resources", resource}} {
		row, err := one(a.DB, "SELECT id FROM ts_"+tc.table+" WHERE id=?", tc.id)
		if err != nil || integer(row["id"]) != tc.id {
			t.Fatal("upgrade changed an existing business record", tc.table, row, err)
		}
	}
	const botID, chatID, messageID = int64(8123456001), int64(8123456002), int64(81)
	if _, err = a.DB.Exec(`INSERT INTO ts_bot_submission_batch_items
		(bot_id,chat_id,message_id,line_no,input_hash,user_id,result,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?, ?,?)`, botID, chatID, messageID, 1, hash("https://t.me/batch_fixture"), user, "{}", now(), now()); err != nil {
		t.Fatal(err)
	}
	pending, err := one(a.DB, `SELECT * FROM ts_bot_submission_batch_items
		WHERE bot_id=? AND chat_id=? AND message_id=? AND line_no=1`, botID, chatID, messageID)
	if err != nil || str(pending["state"]) != "pending" {
		t.Fatal("batch checkpoint must default to pending", pending, err)
	}
	for _, fields := range []struct {
		messageID int64
		lineNo    int64
	}{{messageID, 2}, {messageID + 1, 1}} {
		if _, err = a.DB.Exec(`INSERT INTO ts_bot_submission_batch_items
			(bot_id,chat_id,message_id,line_no,input_hash,user_id,state,result,created_at,updated_at)
			VALUES(?,?,?,?,?,?,'done',?,?,?)`, botID, chatID, fields.messageID, fields.lineNo, hash("line"), user, `{"status":"exists"}`, now(), now()); err != nil {
			t.Fatal("different lines and messages must retain separate checkpoints", err)
		}
	}
	if _, err = a.DB.Exec(`INSERT INTO ts_bot_submission_batch_items
		(bot_id,chat_id,message_id,line_no,input_hash,user_id,result,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?, ?,?)`, botID, chatID, messageID, 1, hash("duplicate"), user, "{}", now(), now()); err == nil {
		t.Fatal("same bot/chat/message/line inserted a duplicate checkpoint")
	}
	const completed = `{"status":"approved","submission_id":42,"title":"保留批次结果"}`
	if _, err = a.DB.Exec(`UPDATE ts_bot_submission_batch_items SET state='done',result=?
		WHERE bot_id=? AND chat_id=? AND message_id=? AND line_no=1`, completed, botID, chatID, messageID); err != nil {
		t.Fatal(err)
	}
	if err = a.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	after, err := one(a.DB, `SELECT * FROM ts_bot_submission_batch_items
		WHERE bot_id=? AND chat_id=? AND message_id=? AND line_no=1`, botID, chatID, messageID)
	if err != nil || str(after["state"]) != "done" || str(after["result"]) != completed ||
		str(after["input_hash"]) != str(pending["input_hash"]) || integer(after["user_id"]) != user ||
		str(after["created_at"]) != str(pending["created_at"]) {
		t.Fatal("repeated migration changed an existing batch checkpoint", after, err)
	}
	count, err := cCount(a.DB, "SELECT COUNT(*) FROM ts_schema_migrations WHERE version=?", botSubmissionBatchesMigration)
	if err != nil || count != 1 {
		t.Fatal("batch migration should be registered exactly once", count, err)
	}
	indexes, err := query(a.DB, `SELECT INDEX_NAME AS name,COLUMN_NAME AS field,SEQ_IN_INDEX AS position
		FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='ts_bot_submission_batch_items'
		ORDER BY index_name,seq_in_index`)
	if err != nil {
		t.Fatal(err)
	}
	pk := []string{}
	cleanupIndexed := false
	for _, index := range indexes {
		if str(index["name"]) == "PRIMARY" {
			pk = append(pk, str(index["field"]))
		}
		if str(index["name"]) == "idx_bot_submission_batch_created" &&
			integer(index["position"]) == 1 && str(index["field"]) == "created_at" {
			cleanupIndexed = true
		}
	}
	if strings.Join(pk, ",") != "bot_id,chat_id,message_id,line_no" || !cleanupIndexed {
		t.Fatal("checkpoint identity or bounded cleanup index missing", indexes)
	}
}
