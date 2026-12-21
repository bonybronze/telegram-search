package app

import (
	"context"
	"testing"
	"time"
)

// A zero expected update ID means all remaining chats must be blocked.
func assertBotQueueClaim(t *testing.T, app *App, botID int64, latest bool, want int64) Row {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	job, err := app.claimBotUpdate(ctx, botID, latest)
	if err != nil {
		t.Fatalf("claim (latest=%t, want %d): %v", latest, want, err)
	}
	if got := integer(job["update_id"]); got != want || (want == 0 && job != nil) {
		t.Fatalf("claim (latest=%t) returned %#v, want update ID %d", latest, job, want)
	}
	return job
}

func TestBotUpdateQueueLockedHeadDoesNotBlockOtherChatsMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974590)
	insertBotUpdateQueueRows(t, app, []Row{
		queueFixtureRow(botID, 101, 1, "pending"),
		queueFixtureRow(botID, 102, 1, "pending"),
		queueFixtureRow(botID, 103, 2, "pending"),
	})

	// Keep the lock alive well past the claim deadline, on a separate connection.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	tx, err := app.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM ts_bot_update_queue
		WHERE bot_id=? AND update_id=? FOR UPDATE`, botID, 101).Scan(&id); err != nil {
		t.Fatal(err)
	}
	assertBotQueueClaim(t, app, botID, false, 103)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	assertBotQueueClaim(t, app, botID, false, 101)
}

func TestBotUpdateQueueFindsReadyChatPastBlockedWindowMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	for i, tc := range []struct {
		name    string
		latest  bool
		running bool
	}{
		{"oldest/live leases", false, true},
		{"oldest/delayed retries", false, false},
		{"latest/live leases", true, true},
		{"latest/delayed retries", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			botID := int64(9053974590 + i)
			until := time.Now().Add(time.Hour).UnixMilli()
			ready := queueFixtureRow(botID, 1000, 999, "pending")
			var rows []Row
			// The fast lane sorts by descending insertion ID, not update ID.
			if tc.latest {
				rows = append(rows, ready)
			}
			// Each successor is due, but its chat head is not. Put more than
			// the original 64 candidate chats ahead of the only runnable one.
			for chat := int64(1); chat <= 80; chat++ {
				head := queueFixtureRow(botID, 2*chat, chat, "pending")
				if tc.running {
					head["state"] = "running"
					head["lease_until"] = until
					head["lease_token"] = "active"
					head["attempts"] = int64(1)
				} else {
					head["not_before"] = until
				}
				rows = append(rows, head, queueFixtureRow(botID, 2*chat+1, chat, "pending"))
			}
			if !tc.latest {
				rows = append(rows, ready)
			}
			insertBotUpdateQueueRows(t, app, rows)
			assertBotQueueClaim(t, app, botID, tc.latest, 1000)
			assertBotQueueClaim(t, app, botID, tc.latest, 0)
		})
	}
}

func TestBotUpdateQueueLateLowerIDWaitsForLiveLeaseMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974590)
	insertBotUpdateQueueRows(t, app, []Row{queueFixtureRow(botID, 202, 1, "pending")})
	running := assertBotQueueClaim(t, app, botID, false, 202)
	insertBotUpdateQueueRows(t, app, []Row{queueFixtureRow(botID, 201, 1, "pending")})
	assertBotQueueClaim(t, app, botID, true, 0)
	assertBotQueueClaim(t, app, botID, false, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := app.finishBotUpdate(ctx, running, nil); err != nil {
		t.Fatal(err)
	}
	assertBotQueueClaim(t, app, botID, true, 201)
}
