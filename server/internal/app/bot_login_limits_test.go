package app

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestBotWebsiteLoginMySQLIssuanceLimitPreservesCode(t *testing.T) {
	f := newBotCommerceFixture(t, 0)
	ctx := context.Background()
	bucket := "bot-login-issue:" + str(f.tgID)
	seedBotInteractionCounter(t, f.a, bucket, 5)
	if err := f.a.botWebsiteLogin(ctx, f.tgID, f.user); err != nil {
		t.Fatal("last permitted login-code request failed", err)
	}
	before, err := one(f.a.DB, "SELECT * FROM ts_bot_login_codes WHERE user_id=? AND used_at IS NULL", f.user["id"])
	if err != nil || before == nil {
		t.Fatal("permitted request did not create a login code", err)
	}
	calls := len(f.calls)
	err = f.a.botWebsiteLogin(ctx, f.tgID, f.user)
	var limited *DomainError
	if !errors.As(err, &limited) || limited.Status != 429 {
		t.Fatal("credential issuance no longer has independent protection", err)
	}
	after, err := one(f.a.DB, "SELECT * FROM ts_bot_login_codes WHERE user_id=? AND used_at IS NULL", f.user["id"])
	if err != nil || encode(before) != encode(after) || len(f.calls) != calls {
		t.Fatal("limited request replaced the existing code or sent a credential", err)
	}
	// Filling a sensitive-action bucket must not restrict ordinary navigation.
	if err := f.a.handleUpdate(ctx, Row{"message": f.message(50, "/start")}, Row{"id": f.botID, "username": "LoginLimitFixtureBot"}); err != nil {
		t.Fatal("credential limit leaked into ordinary /start", err)
	}
	last := object(f.calls[len(f.calls)-1]["params"])
	if last["reply_markup"] == nil || strings.Contains(str(last["text"]), "请求过于频繁") {
		t.Fatal("ordinary /start did not render its menu")
	}
}

func TestBotAuthPromptMySQLIndependentLimit(t *testing.T) {
	f := newAuthFixture(t)
	ctx := context.Background()
	from := f.telegram()
	chat := integer(from["id"])
	ch := f.challenge("login", nil)
	link, err := url.Parse(str(ch["url"]))
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimPrefix(link.Query().Get("start"), "auth_")
	bucket := "bot-auth-prompt:" + str(chat)
	seedBotInteractionCounter(t, f.a, bucket, 12)
	before, err := one(f.a.DB, "SELECT * FROM ts_telegram_auth_challenges WHERE id=?", ch["id"])
	if err != nil {
		t.Fatal(err)
	}
	err = f.a.promptTelegramAuth(ctx, chat, token, from)
	var limited *DomainError
	if !errors.As(err, &limited) || limited.Status != 429 {
		t.Fatal("authorization prompt no longer has independent protection", err)
	}
	after, err := one(f.a.DB, "SELECT * FROM ts_telegram_auth_challenges WHERE id=?", ch["id"])
	if err != nil || encode(before) != encode(after) || len(f.sent) != 0 {
		t.Fatal("limited prompt changed the authorization challenge or sent a message", err)
	}
	// The final permitted request still binds the correct identity and renders
	// the normal confirmation controls; no rate-limiting branch authorizes it.
	seedBotInteractionCounter(t, f.a, bucket, 11)
	if err := f.a.promptTelegramAuth(ctx, chat, token, from); err != nil {
		t.Fatal("last permitted authorization prompt failed", err)
	}
	after, err = one(f.a.DB, "SELECT * FROM ts_telegram_auth_challenges WHERE id=?", ch["id"])
	if err != nil || integer(after["telegram_id"]) != chat || str(after["status"]) != "pending" || len(f.sent) != 1 {
		t.Fatal("permitted prompt bypassed the pending-confirmation boundary", err)
	}
	params := object(f.sent[0]["params"])
	if params["reply_markup"] == nil || integer(params["chat_id"]) != chat {
		t.Fatal("permitted authorization prompt lost its private confirmation controls")
	}
	calls := len(f.sent)
	if err := f.a.promptTelegramAuth(ctx, -chat, token, from); err == nil || len(f.sent) != calls {
		t.Fatal("authorization prompt accepted a non-private chat")
	}
}
