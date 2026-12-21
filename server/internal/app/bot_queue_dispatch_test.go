package app

import (
	"context"
	"testing"
	"time"
)

func TestBotUpdateQueueDispatchIsolatesSlowGroupMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID, slow, fast = int64(123), int64(-100123), int64(-100456)
	const token = "123:fixture"
	a.Env = map[string]string{"telegram.token": token}
	bot := Row{"id": botID, "username": "FixtureBot"}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	type reply struct{ chatID, messageID int64 }
	sent := make(chan reply, 8)
	release := make(chan struct{})
	a.TelegramCall = func(callCtx context.Context, method string, params Row) (Row, error) {
		if method != "sendMessage" || object(params["reply_markup"])["inline_keyboard"] == nil {
			t.Errorf("expected a group management panel, got %s", method)
		}
		got := reply{integer(params["chat_id"]), integer(object(params["reply_parameters"])["message_id"])}
		select {
		case sent <- got:
		case <-callCtx.Done():
			return nil, callCtx.Err()
		}
		if got == (reply{slow, 1}) {
			select {
			case <-release:
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
		}
		return Row{"message_id": got.messageID + 100}, nil
	}
	enqueue := func(chatID, id int64) {
		t.Helper()
		update := Row{"update_id": id, "message": Row{
			"message_id": id, "text": "/start@FixtureBot", "from": Row{"id": 4321},
			"chat": Row{"id": chatID, "type": "supergroup", "title": "Queue fixture"},
		}}
		if err := a.enqueueBotUpdate(ctx, update, bot, hash(token)); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want reply) {
		t.Helper()
		select {
		case got := <-sent:
			if got != want {
				t.Fatalf("received panel reply %+v, want %+v", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for panel reply %+v", want)
		}
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		a.dispatchBotUpdates(ctx, botID)
	}()
	defer func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Error("dispatcher or its workers did not stop")
		}
	}()
	enqueue(slow, 1)
	expect(reply{slow, 1})
	enqueue(slow, 2)
	enqueue(slow, 2) // webhook redelivery
	enqueue(fast, 3)
	expect(reply{fast, 3})
	close(release)
	expect(reply{slow, 2})

	for {
		var completed int
		if err := a.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ts_bot_update_queue
			WHERE bot_id=? AND state='done' AND attempts=1 AND last_error=''`, botID).Scan(&completed); err != nil {
			t.Fatal(err)
		}
		if completed == 3 {
			break
		}
		if !waitContext(ctx, 10*time.Millisecond) {
			t.Fatalf("only %d/3 updates finalized once", completed)
		}
	}
	if len(sent) != 0 {
		t.Fatal("duplicate group reply")
	}
}
