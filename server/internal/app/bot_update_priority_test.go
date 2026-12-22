package app

import (
	"context"
	"fmt"
	"testing"
	"time"
)

type priorityQueueFixtureRow struct {
	updateID int64
	chatID   int64
	chatType string
	text     string
	state    string
	leaseEnd int64
	callback bool
	edited   bool
}

func insertPriorityQueueFixture(t *testing.T, a *App, botID int64, username string, entries []priorityQueueFixtureRow) {
	t.Helper()
	tx, err := a.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO ts_bot_update_queue
		(bot_id,update_id,credential_version,bot_payload,update_payload,chat_id,state,attempts,
		 not_before,lease_until,lease_token,last_error,created_at,updated_at,completed_at)
		VALUES(?,?,?, ?,?,?,?,0,0,?, ?, '', ?, ?, NULL)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	bot := Row{"id": botID, "username": username, "is_bot": true}
	old := time.Now().Add(-52 * time.Minute).Format("2006-01-02 15:04:05")
	for _, entry := range entries {
		message := Row{
			"message_id": entry.updateID,
			"text":       entry.text,
			"from":       Row{"id": int64(4321), "is_bot": false},
			"chat":       Row{"id": entry.chatID, "type": entry.chatType, "title": "Queue fixture"},
		}
		update := Row{"update_id": entry.updateID, "message": message}
		if entry.edited {
			update = Row{"update_id": entry.updateID, "edited_message": message}
		}
		if entry.callback {
			update = Row{"update_id": entry.updateID, "callback_query": Row{
				"id": "fixture-callback", "from": message["from"], "message": message,
			}}
		}
		leaseToken := ""
		if entry.state == "running" {
			leaseToken = fmt.Sprintf("lease-%d", entry.updateID)
		}
		if _, err := stmt.Exec(botID, entry.updateID, hash(fmt.Sprintf("%d:fixture", botID)),
			encode(bot), encode(update), entry.chatID, entry.state, entry.leaseEnd, leaseToken, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestBotUpdateEmergencyStartFindsAgedTargetAndRestoresFIFOAfterProcessingMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID, chatID = int64(9053974711), int64(-1009053974711)
	const username = "FixtureBot"
	a.Env = map[string]string{"telegram.token": "9053974711:fixture"}
	a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		if method != "sendMessage" || integer(params["chat_id"]) != chatID {
			t.Errorf("expected group start panel send to chat %d, got %s %#v", chatID, method, params)
		}
		if object(params["reply_markup"])["inline_keyboard"] == nil {
			t.Errorf("expected a group management panel, got %#v", params["reply_markup"])
		}
		return Row{"message_id": int64(999_001)}, nil
	}

	entries := make([]priorityQueueFixtureRow, 0, botUpdatePriorityBacklog+2)
	for i := int64(1); i <= botUpdatePriorityBacklog+1; i++ {
		entries = append(entries, priorityQueueFixtureRow{
			updateID: 700_000 + i, chatID: chatID, chatType: "supergroup",
			text:  "ordinary queued search",
			state: "pending",
		})
	}
	const startID = int64(702_000)
	entries = append(entries, priorityQueueFixtureRow{
		updateID: startID, chatID: chatID, chatType: "supergroup",
		text: "/start@FixtureBot", state: "pending",
	})
	entries = append(entries,
		priorityQueueFixtureRow{
			updateID: startID + 1, chatID: chatID - 1, chatType: "supergroup",
			text: "/start@AnotherBot", state: "pending",
		},
		priorityQueueFixtureRow{
			updateID: startID + 2, chatID: 4321, chatType: "private",
			text: "/start@FixtureBot", state: "pending",
		},
	)
	insertPriorityQueueFixture(t, a, botID, username, entries)

	priorities, err := a.botPriorityStartCandidates(context.Background(), botID)
	if err != nil {
		t.Fatal("discover aged start:", err)
	}
	if len(priorities) != 1 || priorities[0] != (botPriorityStart{chatID, startID}) {
		t.Fatalf("aged start candidates=%+v, want chat=%d update=%d", priorities, chatID, startID)
	}
	job, err := a.claimBotPriorityStart(context.Background(), botID, chatID, startID)
	if err != nil || job == nil {
		t.Fatalf("claim aged start=%#v, err=%v", job, err)
	}
	if err := a.processBotUpdateJobSafely(context.Background(), job); err != nil {
		t.Fatal("process through full safe update path:", err)
	}
	if err := a.finishBotUpdate(context.Background(), job, nil); err != nil {
		t.Fatal("finish prioritized start:", err)
	}

	// Older queued searches were not discarded. Once the start panel is sent,
	// normal FIFO resumes from the original oldest update.
	first, err := a.claimBotChat(context.Background(), botID, chatID)
	if err != nil || first == nil {
		t.Fatalf("resume FIFO claim=%#v, err=%v", first, err)
	}
	if got := integer(first["update_id"]); got != 700_001 {
		t.Fatalf("FIFO resumed at update %d, want oldest 700001", got)
	}
}

func TestBotUpdateEmergencyStartRespectsRunningAndStatefulBarriersMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID = int64(9053974712)
	const username = "FixtureBot"
	ctx := context.Background()

	tests := []struct {
		name    string
		chatID  int64
		entries []priorityQueueFixtureRow
	}{
		{
			name:   "live same-chat lease",
			chatID: -1009053974712,
			entries: []priorityQueueFixtureRow{
				{updateID: 800_001, chatID: -1009053974712, chatType: "supergroup", text: "older search", state: "running", leaseEnd: time.Now().Add(time.Minute).UnixMilli()},
				{updateID: 800_002, chatID: -1009053974712, chatType: "supergroup", text: "/start@FixtureBot", state: "pending"},
			},
		},
		{
			name:   "preceding command barrier",
			chatID: -1009053974713,
			entries: []priorityQueueFixtureRow{
				{updateID: 801_001, chatID: -1009053974713, chatType: "supergroup", text: "/add", state: "pending"},
				{updateID: 801_002, chatID: -1009053974713, chatType: "supergroup", text: "/start@FixtureBot", state: "pending"},
			},
		},
		{
			name:   "preceding callback barrier",
			chatID: -1009053974714,
			entries: []priorityQueueFixtureRow{
				{updateID: 802_001, chatID: -1009053974714, chatType: "supergroup", state: "pending", callback: true},
				{updateID: 802_002, chatID: -1009053974714, chatType: "supergroup", text: "/start@FixtureBot", state: "pending"},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			insertPriorityQueueFixture(t, a, botID, username, test.entries)
			var startID int64
			for _, entry := range test.entries {
				if entry.text == "/start@FixtureBot" {
					startID = entry.updateID
				}
			}
			job, err := a.claimBotPriorityStart(ctx, botID, test.chatID, startID)
			if err != nil {
				t.Fatal(err)
			}
			if job != nil {
				t.Fatalf("priority start bypassed %s", test.name)
			}
		})
	}
}

func TestBotUpdateEmergencyStartRequiresLargeBacklogAndBotAddressingMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID, chatID = int64(9053974713), int64(-1009053974715)
	entries := []priorityQueueFixtureRow{
		{updateID: 900_001, chatID: chatID, chatType: "supergroup", text: "/start@FixtureBot", state: "pending"},
		{updateID: 900_002, chatID: chatID - 1, chatType: "private", text: "/start@FixtureBot", state: "pending"},
		{updateID: 900_003, chatID: chatID - 2, chatType: "supergroup", text: "/start@SomeOtherBot", state: "pending"},
	}
	insertPriorityQueueFixture(t, a, botID, "FixtureBot", entries)
	candidates, err := a.botPriorityStartCandidates(context.Background(), botID)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 0 {
		t.Fatalf("priority candidates below backlog threshold=%+v, want none", candidates)
	}
	if botUpdateIsGroupStart(Row{"message": Row{
		"text": "/start@SomeOtherBot",
		"from": Row{"id": int64(1)},
		"chat": Row{"id": chatID, "type": "supergroup"},
	}}, Row{"username": "FixtureBot"}) {
		t.Fatal("start addressed to another bot should not enter priority lane")
	}
}

func TestBotUpdateEmergencyStartDoesNotBypassPendingVerificationMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID, chatID = int64(9053974714), int64(-1009053974716)
	insertPriorityQueueFixture(t, a, botID, "FixtureBot", []priorityQueueFixtureRow{
		{updateID: 910_001, chatID: chatID, chatType: "supergroup", text: "ordinary search", state: "pending"},
		{updateID: 910_002, chatID: chatID, chatType: "supergroup", text: "/start@FixtureBot", state: "pending"},
	})
	if _, err := a.DB.Exec(`INSERT INTO ts_bot_verifications
		(bot_id,chat_id,user_id,state,answer_hashes,payload,reply_context,expires_at)
		VALUES(?,?,?,'pending','[]','{}','{}',?)`,
		botID, chatID, int64(4321), cDate(time.Now().Add(time.Hour))); err != nil {
		t.Fatal("insert verification barrier:", err)
	}
	job, err := a.claimBotPriorityStart(context.Background(), botID, chatID, 910_002)
	if err != nil {
		t.Fatal(err)
	}
	if job != nil {
		t.Fatal("priority start bypassed a pending group verification")
	}
}

func TestBotUpdateForcedFIFOStaysSuppressedUntilDelayedHeadCanBeClaimedMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID, chatID = int64(9053974715), int64(-1009053974717)
	a.Env = map[string]string{"telegram.token": "9053974715:fixture"}
	insertPriorityQueueFixture(t, a, botID, "FixtureBot", []priorityQueueFixtureRow{
		{updateID: 920_001, chatID: chatID, chatType: "supergroup", text: "ordinary queued message", state: "pending", edited: true},
	})
	delayedUntil := time.Now().Add(time.Minute).UnixMilli()
	if _, err := a.DB.Exec(`UPDATE ts_bot_update_queue SET not_before=? WHERE bot_id=? AND update_id=?`,
		delayedUntil, botID, int64(920_001)); err != nil {
		t.Fatal("delay FIFO head:", err)
	}

	more, claimed, pending := a.runBotChatTurn(context.Background(), botID, chatID, 0, true)
	if more || claimed || !pending {
		t.Fatalf("forced FIFO before not_before: more=%v claimed=%v pending=%v, want false,false,true", more, claimed, pending)
	}

	// A later priority scan must leave this chat alone; simulating its due-head
	// discovery routes it back through the ordinary FIFO claimant.
	if _, err := a.DB.Exec(`UPDATE ts_bot_update_queue SET not_before=0 WHERE bot_id=? AND update_id=?`,
		botID, int64(920_001)); err != nil {
		t.Fatal("release FIFO head:", err)
	}
	more, claimed, pending = a.runBotChatTurn(context.Background(), botID, chatID, 0, true)
	if !claimed || pending || !more {
		t.Fatalf("forced FIFO once due: more=%v claimed=%v pending=%v, want true,true,false", more, claimed, pending)
	}
	var state string
	if err := a.DB.QueryRow(`SELECT state FROM ts_bot_update_queue WHERE bot_id=? AND update_id=?`,
		botID, int64(920_001)).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "done" {
		t.Fatalf("FIFO head state=%q, want done", state)
	}
}
