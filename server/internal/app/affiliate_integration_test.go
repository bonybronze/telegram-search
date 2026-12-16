package app

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
)

func TestAffiliateAttributionAndSettlementMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	owner, friend, buyer := commerceTestUser(t, a), commerceTestUser(t, a), commerceTestUser(t, a)
	a.setWorkerState("bot", Row{"username": "FixtureBot", "name": "测试搜索"})
	summary := func(user int64) Row {
		t.Helper()
		s, err := a.AffiliateSummary(user)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	bind := func(user, inviter int64, want bool) {
		t.Helper()
		code := str(summary(inviter)["invite_code"])
		bound, err := a.BindAffiliateInvite(user, code)
		if err != nil || bound != want {
			t.Fatalf("bind %d to %d = %t: %v", user, inviter, bound, err)
		}
	}
	bind(owner, owner, false)
	bind(buyer, friend, true)
	bind(friend, owner, true)
	bind(buyer, owner, false)
	bind(owner, buyer, false)
	s := summary(owner)
	if integer(s["direct_invites"]) != 1 || integer(s["team_invites"]) != 2 || !strings.HasPrefix(str(s["invite_link"]), "https://t.me/FixtureBot?start=ref_") {
		t.Fatal("incorrect first-touch attribution or share link", s)
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	balance := func(user, pending, available int64) {
		t.Helper()
		s := summary(user)
		if str(s["pending"]) != FormatMoney(pending) || str(s["available"]) != FormatMoney(available) {
			t.Fatalf("user %d expected pending %d, available %d: %#v", user, pending, available, s)
		}
	}
	check(a.QueueAffiliateSearchReward(buyer, "disabled"))
	balance(friend, 0, 0)
	_, err := a.saveCommerceConfig(Row{"affiliate_enabled": true}, 0)
	check(err)
	view := Row{"user_id": owner, "telegram_user_id": 123456789, "chat_id": 123456789, "state": "affiliate", "id": "fixture", "revision": 1}
	text, buttons, err := a.botCommerceView(view)
	check(err)
	for _, value := range []string{"Go 财务测试", "<code>123456789</code>", "测试搜索", "0.000001 USDT", "30%", str(s["invite_link"])} {
		if !strings.Contains(text, value) {
			t.Fatalf("missing %q in affiliate view: %s", value, text)
		}
	}
	if len(buttons) == 0 || len(buttons[0]) != 2 || !strings.HasPrefix(str(buttons[0][1]["url"]), "https://t.me/share/url?") || str(buttons[0][1]["icon_custom_emoji_id"]) == "" {
		t.Fatal("missing Telegram share or refresh control", buttons)
	}
	for range 2 {
		check(a.QueueAffiliateSearchReward(buyer, "same-message"))
		check(a.QueueAffiliateSearchRewardFor(buyer, friend, "same-message"))
		check(a.QueueAffiliateSearchRewardFor(buyer, owner, "same-message"))
		check(a.QueueAffiliateSearchRewardFor(buyer, buyer, "same-message"))
	}
	balance(friend, 1, 0)
	balance(owner, 1, 0)
	balance(buyer, 0, 0)
	commission := func(order int64, refund bool) {
		t.Helper()
		_, err := cTx(a, func(tx *sql.Tx) (Row, error) {
			if refund {
				return nil, reverseAffiliateAdCommission(tx, order)
			}
			return nil, queueAffiliateAdCommission(tx, buyer, order, 10_000_001)
		})
		check(err)
	}
	commission(101, false)
	commission(101, false)
	commission(102, false)
	commission(102, true)
	balance(friend, 3_000_001, 0)
	balance(owner, 1, 0)
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		wg.Go(func() { errs <- a.AffiliateSettlementOnce(context.Background()) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		check(err)
	}
	balance(friend, 0, 3_000_001)
	balance(owner, 0, 1)
	commission(101, true)
	commission(101, true)
	balance(friend, 0, 1)
	_, err = a.saveCommerceConfig(Row{"affiliate_enabled": false}, 0)
	check(err)
	check(a.QueueAffiliateSearchReward(buyer, "disabled-again"))
	balance(friend, 0, 1)
}
