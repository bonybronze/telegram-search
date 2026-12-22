package app

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func insertBotUpdateQueueRows(t *testing.T, app *App, rows []Row) {
	t.Helper()
	tx, err := app.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO ts_bot_update_queue
		(bot_id,update_id,credential_version,bot_payload,update_payload,chat_id,state,attempts,not_before,lease_until,lease_token,last_error,created_at,updated_at,completed_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.Exec(
			row["bot_id"], row["update_id"], row["credential_version"],
			"{}", "{}", row["chat_id"], row["state"], row["attempts"],
			row["not_before"], row["lease_until"], row["lease_token"], "",
			now(), now(), row["completed_at"],
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func queueFixtureRow(botID, updateID, chatID int64, state string) Row {
	return Row{
		"bot_id": botID, "update_id": updateID, "credential_version": "queue-test",
		"chat_id": chatID, "state": state, "attempts": int64(0),
		"not_before": int64(0), "lease_until": int64(0), "lease_token": "",
		"completed_at": nil,
	}
}

func TestBotQueueStatusCapsLargeBacklogsMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID = int64(42001)
	const otherBotID = int64(42002)
	rows := make([]Row, 0, 3*(botQueueStatusCountLimit+1)+25)
	for i := int64(1); i <= botQueueStatusCountLimit+1; i++ {
		rows = append(rows, queueFixtureRow(botID, i, i, "pending"))
		rows = append(rows, queueFixtureRow(botID, 10_000+i, 20_000+i, "running"))
		rows = append(rows, queueFixtureRow(botID, 20_000+i, 40_000+i, "dead"))
	}
	for i := int64(1); i <= 25; i++ {
		rows = append(rows, queueFixtureRow(otherBotID, i, 60_000+i, "pending"))
	}
	insertBotUpdateQueueRows(t, a, rows)

	old := time.Now().Add(-130 * time.Second).In(location).Format("2006-01-02 15:04:05")
	if _, err := a.DB.Exec(`UPDATE ts_bot_update_queue SET created_at=? WHERE bot_id=? AND update_id=1`, old, botID); err != nil {
		t.Fatal(err)
	}
	status := a.botQueueStatus(botID)
	if !boolean(status["available"]) {
		t.Fatalf("queue status unavailable: %#v", status)
	}
	for _, field := range []string{"pending", "processing", "dead"} {
		if got := integer(status[field]); got != botQueueStatusCountLimit {
			t.Errorf("%s=%d, want capped count %d", field, got, botQueueStatusCountLimit)
		}
		if !boolean(status[field+"_capped"]) {
			t.Errorf("%s count did not report that it was capped", field)
		}
	}
	if got := integer(status["oldest_pending_seconds"]); got < 120 {
		t.Errorf("oldest pending age=%d seconds, want at least 120", got)
	}
}

func TestBotUpdateQueueClaimKeepsChatOrderWithLargeHistoryMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974590)
	history := make([]Row, 0, 25_000)
	old := time.Now().Add(-31 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	for id := int64(1); id <= 25_000; id++ {
		row := queueFixtureRow(botID, id, id%97+1, "done")
		row["completed_at"] = old
		history = append(history, row)
	}
	history = append(history,
		queueFixtureRow(botID, 100_001, 77, "pending"),
		queueFixtureRow(botID, 100_002, 77, "pending"),
		queueFixtureRow(botID, 100_003, 78, "pending"),
	)
	insertBotUpdateQueueRows(t, app, history)

	first, err := app.claimBotUpdate(context.Background(), botID)
	if err != nil || first == nil {
		t.Fatalf("claim first update = %#v, err=%v", first, err)
	}
	if got := integer(first["update_id"]); got != 100_001 {
		t.Fatalf("first claimed update_id=%d, want 100001", got)
	}
	if err := app.finishBotUpdate(context.Background(), first, nil); err != nil {
		t.Fatal(err)
	}
	second, err := app.claimBotUpdate(context.Background(), botID)
	if err != nil || second == nil {
		t.Fatalf("claim second update = %#v, err=%v", second, err)
	}
	if got := integer(second["update_id"]); got != 100_002 {
		t.Fatalf("second claimed update_id=%d, want 100002", got)
	}
}

func TestBotUpdateQueueClaimRecoversExpiredLeaseBeforeLaterMessage(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974590)
	rows := []Row{
		queueFixtureRow(botID, 200_001, 88, "running"),
		queueFixtureRow(botID, 200_002, 88, "pending"),
	}
	rows[0]["attempts"] = int64(1)
	rows[0]["lease_until"] = time.Now().Add(-time.Minute).UnixMilli()
	rows[0]["lease_token"] = "expired-token"
	insertBotUpdateQueueRows(t, app, rows)

	job, err := app.claimBotUpdate(context.Background(), botID)
	if err != nil || job == nil {
		t.Fatalf("claim expired lease = %#v, err=%v", job, err)
	}
	if got := integer(job["update_id"]); got != 200_001 {
		t.Fatalf("claimed update_id=%d, want expired 200001", got)
	}
	if got := integer(job["attempts"]); got != 2 {
		t.Fatalf("claimed attempts=%d, want 2", got)
	}
}

func TestBotUpdateQueueClaimDoesNotDuplicateConcurrentClaimsMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974590)
	const jobs = 24
	rows := make([]Row, 0, jobs)
	for i := int64(0); i < jobs; i++ {
		rows = append(rows, queueFixtureRow(botID, 300_000+i, 1_000+i, "pending"))
	}
	insertBotUpdateQueueRows(t, app, rows)

	start := make(chan struct{})
	results := make(chan int64, jobs)
	errs := make(chan error, jobs)
	var wg sync.WaitGroup
	for i := 0; i < jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			job, err := app.claimBotUpdate(context.Background(), botID)
			if err != nil {
				errs <- err
				return
			}
			if job != nil {
				results <- integer(job["id"])
			}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	claimed := make([]int64, 0, jobs)
	for id := range results {
		claimed = append(claimed, id)
	}
	slices.Sort(claimed)
	if len(claimed) != jobs {
		t.Fatalf("claimed %d/%d jobs; ids=%v", len(claimed), jobs, claimed)
	}
	for i := 1; i < len(claimed); i++ {
		if claimed[i] == claimed[i-1] {
			t.Fatalf("duplicate claim id=%d", claimed[i])
		}
	}
	var running int
	if err := app.DB.QueryRow("SELECT COUNT(*) FROM ts_bot_update_queue WHERE bot_id=? AND state='running'", botID).Scan(&running); err != nil {
		t.Fatal(err)
	}
	if running != jobs {
		t.Fatalf("running rows=%d, want %d", running, jobs)
	}
}

func TestBotUpdateQueueClaimSameChatHasOneActiveHeadMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974590)
	const workers = 16
	rows := []Row{
		queueFixtureRow(botID, 350_001, 1_050, "pending"),
		queueFixtureRow(botID, 350_002, 1_050, "pending"),
		queueFixtureRow(botID, 350_003, 1_050, "pending"),
	}
	insertBotUpdateQueueRows(t, app, rows)

	claimRound := func(wantUpdateID int64) Row {
		t.Helper()
		start := make(chan struct{})
		results := make(chan Row, workers)
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				job, err := app.claimBotUpdate(context.Background(), botID, true)
				if err != nil {
					errs <- err
					return
				}
				if job != nil {
					results <- job
				}
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		close(errs)
		for err := range errs {
			t.Fatal("concurrent same-chat claim failed:", err)
		}
		claimed := make([]Row, 0, 1)
		for job := range results {
			claimed = append(claimed, job)
		}
		if len(claimed) != 1 {
			t.Fatalf("same chat produced %d simultaneous claims, want exactly one", len(claimed))
		}
		if got := integer(claimed[0]["update_id"]); got != wantUpdateID {
			t.Fatalf("same-chat claim update_id=%d, want head %d", got, wantUpdateID)
		}
		return claimed[0]
	}

	first := claimRound(350_001)
	var running, pending int
	if err := app.DB.QueryRow(`SELECT
		SUM(state='running'),SUM(state='pending')
		FROM ts_bot_update_queue WHERE bot_id=? AND chat_id=?`, botID, 1_050).Scan(&running, &pending); err != nil {
		t.Fatal(err)
	}
	if running != 1 || pending != 2 {
		t.Fatalf("same-chat states after first claim: running=%d pending=%d", running, pending)
	}
	if err := app.finishBotUpdate(context.Background(), first, nil); err != nil {
		t.Fatal("finish first same-chat head:", err)
	}

	second := claimRound(350_002)
	if err := app.finishBotUpdate(context.Background(), second, nil); err != nil {
		t.Fatal("finish second same-chat head:", err)
	}
	third := claimRound(350_003)
	if err := app.finishBotUpdate(context.Background(), third, nil); err != nil {
		t.Fatal("finish third same-chat head:", err)
	}
}

func TestBotUpdateQueueClaimIgnoresDelayedRetry(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974590)
	row := queueFixtureRow(botID, 400_001, 99, "pending")
	row["not_before"] = time.Now().Add(time.Hour).UnixMilli()
	insertBotUpdateQueueRows(t, app, []Row{row})
	job, err := app.claimBotUpdate(context.Background(), botID)
	if err != nil {
		t.Fatal(err)
	}
	if job != nil {
		t.Fatalf("claimed delayed retry: %#v", job)
	}
	var state string
	if err := app.DB.QueryRow("SELECT state FROM ts_bot_update_queue WHERE bot_id=? AND update_id=?", botID, row["update_id"]).Scan(&state); err != nil {
		t.Fatal(fmt.Errorf("read delayed row: %w", err))
	}
	if state != "pending" {
		t.Fatalf("delayed row state=%q, want pending", state)
	}
}

func TestBotUpdateQueuePriorityFastLanePrefersNewChatWithoutSkippingHead(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974590)

	// Insert an older chat backlog first. Its rows have lower queue IDs, so the
	// fast lane should leave them behind when a newer chat is ready.
	rows := []Row{
		queueFixtureRow(botID, 500_001, 501, "pending"),
		queueFixtureRow(botID, 500_002, 501, "pending"),
		queueFixtureRow(botID, 600_001, 602, "pending"),
		queueFixtureRow(botID, 600_002, 602, "pending"),
	}
	insertBotUpdateQueueRows(t, app, rows)

	first, err := app.claimBotUpdate(context.Background(), botID, true)
	if err != nil || first == nil {
		t.Fatalf("priority claim = %#v, err=%v", first, err)
	}
	if got := integer(first["chat_id"]); got != 602 {
		t.Fatalf("priority claim chat_id=%d, want new chat 602", got)
	}
	if got := integer(first["update_id"]); got != 600_001 {
		t.Fatalf("priority claim update_id=%d, want chat head 600001", got)
	}

	// Completing the head exposes the next update from the same chat. The
	// fast lane must never jump to 600002 while 600001 is still pending.
	if err := app.finishBotUpdate(context.Background(), first, nil); err != nil {
		t.Fatal(err)
	}
	second, err := app.claimBotUpdate(context.Background(), botID, true)
	if err != nil || second == nil {
		t.Fatalf("priority second claim = %#v, err=%v", second, err)
	}
	if got := integer(second["chat_id"]); got != 602 {
		t.Fatalf("priority second claim chat_id=%d, want same chat 602", got)
	}
	if got := integer(second["update_id"]); got != 600_002 {
		t.Fatalf("priority second claim update_id=%d, want 600002", got)
	}
}
