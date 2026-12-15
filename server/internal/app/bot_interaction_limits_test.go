package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Existing counters may survive a deployment. Ordinary interaction must not
// read or increment those counters, without weakening sensitive operations.
func seedBotInteractionCounter(t *testing.T, a *App, bucket string, hits int) {
	t.Helper()
	if _, err := a.DB.Exec(`INSERT INTO ts_rate_limits(bucket,hits,expires_at) VALUES(?,?,?)
		ON DUPLICATE KEY UPDATE hits=VALUES(hits),expires_at=VALUES(expires_at)`,
		bucket, hits, future(time.Hour)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = a.DB.Exec("DELETE FROM ts_rate_limits WHERE bucket=?", bucket)
	})
}

func TestBotMySQLOrdinaryInteractionsIgnoreLegacyQuotas(t *testing.T) {
	for _, chatType := range []string{"private", "supergroup"} {
		t.Run(chatType, func(t *testing.T) {
			f := newBotGroupFixture(t, chatType, 0)
			if chatType == "private" {
				f.chat = Row{"id": f.from["id"], "type": "private"}
				transport := f.a.TelegramCall
				f.a.TelegramCall = func(ctx context.Context, method string, params Row) (Row, error) {
					result, err := transport(ctx, method, params)
					if err == nil && method == "editMessageText" {
						result["message_id"] = params["message_id"]
					}
					return result, err
				}
			} else {
				f.join()
			}
			f.seedResources()
			f.trustIfRequired()
			botID, userID, chatID := integer(f.bot["id"]), integer(f.from["id"]), integer(f.chat["id"])
			buckets := []string{
				"bot:" + str(userID),
				"bot-callback:" + str(userID),
				fmt.Sprintf("guard-search:%d:%d", botID, userID),
				fmt.Sprintf("guard-chat:%d:%d", botID, chatID),
			}
			for _, bucket := range buckets {
				seedBotInteractionCounter(t, f.a, bucket, 100_000)
			}

			f.update(Row{"message": f.message()})
			session := f.session()
			if integer(session["revision"]) != 1 || integer(session["page"]) != 1 {
				t.Fatal("legacy quota blocked an ordinary keyword search")
			}
			for _, tc := range []struct {
				action string
				page   int64
				kind   string
			}{{"p2", 2, ""}, {"tchannel", 1, "channel"}} {
				f.calls = nil
				f.update(Row{"callback_query": Row{
					"id": "quota-fixture-" + tc.action, "from": f.from,
					"data":    fmt.Sprintf("s:%s:%d:%s", str(session["id"]), integer(session["revision"]), tc.action),
					"message": Row{"chat": f.chat, "message_id": session["message_id"]},
				}})
				next := f.session()
				if integer(next["revision"]) != integer(session["revision"])+1 ||
					integer(next["page"]) != tc.page || str(next["type"]) != tc.kind {
					t.Fatal("legacy quota blocked pagination or category filtering", tc.action)
				}
				if len(f.calls) != 2 || str(f.calls[1]["method"]) != "editMessageText" {
					t.Fatal("ordinary callback did not update its search message", tc.action, f.calls)
				}
				session = next
			}

			if chatType == "private" {
				f.update(Row{"message": catalogMerge(f.message(), Row{"text": "/start", "message_id": 102})})
				f.calls = nil
				f.update(Row{"callback_query": Row{
					"id": "quota-fixture-menu", "from": f.from,
					"data":    "m:" + hash(encode(f.a.botMenu()))[:10] + ":home",
					"message": Row{"chat": f.chat, "message_id": f.nextMessage},
				}})
				found := false
				for _, call := range f.calls {
					params := object(call["params"])
					if (str(call["method"]) == "sendMessage" || str(call["method"]) == "editMessageText") && params["reply_markup"] != nil {
						found = true
					}
					if strings.Contains(str(params["text"]), "请求过于频繁") {
						t.Fatal("legacy quota blocked private start or home menu")
					}
				}
				if !found {
					t.Fatal("private home callback did not render the menu")
				}
			}
			for _, bucket := range buckets {
				row, err := one(f.a.DB, "SELECT hits FROM ts_rate_limits WHERE bucket=?", bucket)
				if err != nil || integer(row["hits"]) != 100_000 {
					t.Fatal("ordinary interaction still consulted or consumed a legacy quota", bucket, row, err)
				}
			}
		})
	}
}

func TestBotCommerceMySQLCallbackQuotaIsIndependent(t *testing.T) {
	f := newBotCommerceFixture(t, 0)
	f.open("home")
	seedBotInteractionCounter(t, f.a, "bot-callback:"+str(f.tgID), 100_000)
	f.click("home")
	before := f.session()
	callCount := len(f.calls)
	seedBotInteractionCounter(t, f.a, "bot-commerce-callback:"+str(f.tgID), 40)
	err := f.a.botCommerceCallback(context.Background(), f.callback("home"), f.botID)
	var limited *DomainError
	if !errors.As(err, &limited) || limited.Status != 429 {
		t.Fatal("wallet callback no longer enforces its independent safety quota", err)
	}
	if len(f.calls) != callCount || integer(f.session()["revision"]) != integer(before["revision"]) {
		t.Fatal("a limited wallet callback sent a message or changed financial conversation state")
	}
}

func TestBotSecurityMySQLRetiresLegacySearchLimits(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	if err := a.saveSetting("bot_security", encode(Row{
		"private_mode": "emoji", "trust_minutes": 45,
		"search_limit": 1, "group_limit": 1,
	})); err != nil {
		t.Fatal(err)
	}
	settings := a.securitySettings()
	if settings["search_limit"] != nil || settings["group_limit"] != nil {
		t.Fatal("retired search quotas are still exposed as effective settings", settings)
	}
	if str(settings["private_mode"]) != "emoji" || integer(settings["trust_minutes"]) != 45 ||
		integer(settings["max_attempts"]) != 3 || integer(settings["cooldown_seconds"]) != 300 {
		t.Fatal("retiring search quotas changed the CAPTCHA protection policy", settings)
	}
}

func TestBotSecurityMySQLLegacyRoleRemainsEditable(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	role, err := a.catalogSaveRole(Row{
		"name": "legacy_search_quota_role", "status": 1,
		"permissions": []any{"bot_security.read", "bot_security.update"},
		"fields":      Row{"bot_security": Row{"private_mode": "write"}},
	}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"search_limit", "group_limit"} {
		if _, err = a.DB.Exec("INSERT INTO ts_role_fields(role_id,resource,field,can_read,can_write) VALUES(?,'bot_security',?,1,1)", role["id"], field); err != nil {
			t.Fatal(err)
		}
	}
	roles, err := a.catalogRoles()
	if err != nil || len(roles) != 1 {
		t.Fatalf("expected fixture role: %#v (%v)", roles, err)
	}
	fields := object(object(roles[0]["fields"])["bot_security"])
	if fields["search_limit"] != nil || fields["group_limit"] != nil || str(fields["private_mode"]) != "write" {
		t.Fatal("retired role fields were returned or an active permission was lost", fields)
	}
	payload := decode(encode(Row{
		"name": "legacy_search_quota_role_edited", "status": 1,
		"permissions": roles[0]["permissions"], "fields": roles[0]["fields"],
	}))
	if _, err = a.catalogSaveRole(payload, 0, integer(role["id"])); err != nil {
		t.Fatal("legacy role could not be edited after retiring quota fields", err)
	}
}
