package app

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

type affiliateSearchConfigCache struct {
	enabled      bool
	searchReward int64
	expiresAt    time.Time
}

const affiliateSearchConfigTTL = 2 * time.Second

func (a *App) affiliateSearchSettings() (affiliateSearchConfigCache, error) {
	a.affiliateConfigMu.Lock()
	defer a.affiliateConfigMu.Unlock()
	if a.affiliateConfig.expiresAt.After(time.Now()) {
		return a.affiliateConfig, nil
	}
	config, err := commerceConfig(a.DB)
	if err != nil {
		return affiliateSearchConfigCache{}, err
	}
	reward, err := ParseMoney(config["affiliate_search_reward"], false)
	if err != nil {
		return affiliateSearchConfigCache{}, err
	}
	a.affiliateConfig = affiliateSearchConfigCache{
		enabled:      boolean(config["affiliate_enabled"]),
		searchReward: reward,
		expiresAt:    time.Now().Add(affiliateSearchConfigTTL),
	}
	return a.affiliateConfig, nil
}

func (a *App) invalidateAffiliateSearchSettings() {
	a.affiliateConfigMu.Lock()
	a.affiliateConfig.expiresAt = time.Time{}
	a.affiliateConfigMu.Unlock()
}

// BindAffiliateInvite applies first-touch attribution once. The closure table
// keeps team counts bounded to an indexed count even as the referral tree grows.
func (a *App) BindAffiliateInvite(userID int64, code string) (bool, error) {
	code = strings.TrimSpace(strings.ToLower(code))
	if userID < 1 || len(code) != 32 {
		return false, nil
	}
	bound, err := cTx(a, func(tx *sql.Tx) (Row, error) {
		inviter, err := cOne(tx, "SELECT user_id FROM ts_affiliate_codes WHERE code=?", code)
		if err != nil {
			return nil, err
		}
		if inviter == nil || integer(inviter["user_id"]) == userID {
			return nil, nil
		}
		inviterID := integer(inviter["user_id"])
		// Lock both accounts in a stable order. This serializes competing
		// first-touch links and prevents two simultaneous binds forming a cycle.
		locked, err := query(tx, "SELECT id,status FROM ts_users WHERE id IN (?,?) ORDER BY id FOR UPDATE", min(userID, inviterID), max(userID, inviterID))
		if err != nil {
			return nil, err
		}
		if len(locked) != 2 || !boolean(locked[0]["status"]) || !boolean(locked[1]["status"]) {
			return nil, nil
		}
		existing, err := cOne(tx, "SELECT inviter_user_id FROM ts_affiliate_relations WHERE invitee_user_id=?", userID)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			return nil, nil
		}
		// An account can share its link before it is invited. Refuse a later
		// attribution to one of its own descendants, which would create a cycle.
		cycle, err := cCount(tx, "SELECT COUNT(*) FROM ts_affiliate_closure WHERE ancestor_user_id=? AND descendant_user_id=?", userID, inviterID)
		if err != nil {
			return nil, err
		}
		if cycle > 0 {
			return nil, nil
		}
		if _, err = tx.Exec("INSERT IGNORE INTO ts_affiliate_closure(ancestor_user_id,descendant_user_id,depth) VALUES(?,?,0),(?,?,0)", inviterID, inviterID, userID, userID); err != nil {
			return nil, err
		}
		if _, err = tx.Exec("INSERT INTO ts_affiliate_relations(invitee_user_id,inviter_user_id,code,created_at) VALUES(?,?,?,?)", userID, inviterID, code, now()); err != nil {
			return nil, err
		}
		// Support binding after this account already invited others: add every
		// inviter ancestor to every existing invitee descendant with composed
		// depth. First-touch prevents reparenting after this relation is set.
		if _, err = tx.Exec(`INSERT IGNORE INTO ts_affiliate_closure(ancestor_user_id,descendant_user_id,depth)
			SELECT upper.ancestor_user_id,lower.descendant_user_id,upper.depth+1+lower.depth
			FROM ts_affiliate_closure upper
			JOIN ts_affiliate_closure lower
			WHERE upper.descendant_user_id=? AND lower.ancestor_user_id=?`, inviterID, userID); err != nil {
			return nil, err
		}
		return Row{}, nil
	})
	return bound != nil && err == nil, err
}

func (a *App) ensureAffiliateCode(userID int64) (string, error) {
	if code, err := cOne(a.DB, "SELECT code FROM ts_affiliate_codes WHERE user_id=?", userID); err != nil {
		return "", err
	} else if code != nil {
		return str(code["code"]), nil
	}
	for attempt := 0; attempt < 5; attempt++ {
		value := randomHex(16)
		_, err := a.DB.Exec("INSERT IGNORE INTO ts_affiliate_codes(user_id,code,created_at) VALUES(?,?,?)", userID, value, now())
		if err != nil {
			return "", err
		}
		code, err := cOne(a.DB, "SELECT code FROM ts_affiliate_codes WHERE user_id=?", userID)
		if err != nil {
			return "", err
		}
		if code != nil {
			return str(code["code"]), nil
		}
	}
	return "", cErr(503, "暂时无法生成邀请链接，请稍后重试。")
}

// QueueAffiliateSearchReward stores an idempotent, low-contention ledger event.
// It intentionally does not lock the beneficiary account on the search path;
// batched settlement moves pending value into the account asynchronously.
func (a *App) QueueAffiliateSearchReward(inviteeUserID int64, eventKey string) error {
	if inviteeUserID < 1 || strings.TrimSpace(eventKey) == "" {
		return nil
	}
	settings, err := a.affiliateSearchSettings()
	if err != nil || !settings.enabled {
		return err
	}
	return a.queueAffiliateDirectSearchReward(inviteeUserID, eventKey, settings.searchReward)
}

// QueueAffiliateSearchRewardFor is also used for the Telegram user who added the
// Bot to a search group. Any eligible searcher in that group may reward its inviter;
// this is independent of the searcher's own direct inviter.
func (a *App) QueueAffiliateSearchRewardFor(inviteeUserID, beneficiaryUserID int64, eventKey string) error {
	if inviteeUserID < 1 || beneficiaryUserID < 1 || inviteeUserID == beneficiaryUserID || strings.TrimSpace(eventKey) == "" {
		return nil
	}
	settings, err := a.affiliateSearchSettings()
	if err != nil || !settings.enabled {
		return err
	}
	return a.queueAffiliateSearchRewardFor(inviteeUserID, beneficiaryUserID, eventKey, settings.searchReward)
}

func (a *App) queueAffiliateDirectSearchReward(inviteeUserID int64, eventKey string, amount int64) error {
	if inviteeUserID < 1 || strings.TrimSpace(eventKey) == "" || amount < 1 {
		return nil
	}
	keyHash := hash(eventKey)[:40]
	_, err := a.DB.Exec(`INSERT IGNORE INTO ts_affiliate_events
		(event_key,event_type,inviter_user_id,source_user_id,amount,status,created_at)
		SELECT CONCAT('search:',?,':',r.inviter_user_id),'search',
			r.inviter_user_id,source.id,?,'pending',?
		FROM ts_affiliate_relations r
		JOIN ts_users payee ON payee.id=r.inviter_user_id AND payee.status=1
		JOIN ts_users source ON source.id=r.invitee_user_id AND source.status=1
		WHERE r.invitee_user_id=?`,
		keyHash, amount, now(), inviteeUserID)
	return err
}

func (a *App) queueAffiliateSearchRewardFor(inviteeUserID, beneficiaryUserID int64, eventKey string, amount int64) error {
	if inviteeUserID < 1 || beneficiaryUserID < 1 || inviteeUserID == beneficiaryUserID || strings.TrimSpace(eventKey) == "" || amount < 1 {
		return nil
	}
	// A compact, ASCII-only idempotency key bounds input size and avoids
	// accidental collisions across beneficiaries of one group search.
	key := fmt.Sprintf("search:%s:%d", hash(eventKey)[:40], beneficiaryUserID)
	_, err := a.DB.Exec(`INSERT IGNORE INTO ts_affiliate_events
		(event_key,event_type,inviter_user_id,source_user_id,amount,status,created_at)
		SELECT ?,'search',?, ?,?,'pending',?
		FROM ts_users payee JOIN ts_users source ON source.id=?
		WHERE payee.id=? AND payee.status=1 AND source.status=1`,
		key, beneficiaryUserID, inviteeUserID, amount, now(), inviteeUserID, beneficiaryUserID)
	return err
}

// AffiliateSummary formats integer micro-USDT as decimal strings for both clients.
func (a *App) AffiliateSummary(userID int64) (Row, error) {
	if userID < 1 {
		return nil, cErr(401, "请先登录。")
	}
	user, err := cOne(a.DB, "SELECT display_name FROM ts_users WHERE id=?", userID)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, cErr(404, "用户不存在。")
	}
	code, err := a.ensureAffiliateCode(userID)
	if err != nil {
		return nil, err
	}
	config, err := commerceConfig(a.DB)
	if err != nil {
		return nil, err
	}
	summary, err := cOne(a.DB, `SELECT
		(SELECT COUNT(*) FROM ts_affiliate_relations WHERE inviter_user_id=?) AS direct_invites,
		(SELECT COUNT(*) FROM ts_affiliate_closure WHERE ancestor_user_id=? AND depth>0) AS team_invites,
		COALESCE((SELECT available FROM ts_affiliate_accounts WHERE user_id=?),0) AS available,
		COALESCE((SELECT withdrawn FROM ts_affiliate_accounts WHERE user_id=?),0) AS withdrawn,
		COALESCE((SELECT SUM(amount) FROM ts_affiliate_events WHERE inviter_user_id=? AND status='pending'),0) AS pending`,
		userID, userID, userID, userID, userID)
	if err != nil {
		return nil, err
	}
	bot, botErr := a.botCredentials()
	botMetadata := object(bot["bot"])
	username := str(botMetadata["username"])
	botName := str(botMetadata["name"])
	if botErr != nil || username == "" {
		state := a.workerState("bot")
		if username == "" {
			username = str(state["username"])
		}
		if botName == "" {
			botName = str(state["name"])
		}
	}
	username = strings.TrimPrefix(strings.TrimSpace(username), "@")
	if strings.TrimSpace(botName) == "" {
		botName = "Telegram 搜索机器人"
	}
	inviteLink := ""
	if username != "" {
		inviteLink = fmt.Sprintf("https://t.me/%s?start=ref_%s", username, code)
	}
	reward, err := ParseMoney(config["affiliate_search_reward"], false)
	if err != nil {
		return nil, err
	}
	bps := integer(config["affiliate_ad_commission_bps"])
	rate := fmt.Sprintf("%d.%02d", bps/100, bps%100)
	rate = strings.TrimRight(strings.TrimRight(rate, "0"), ".") + "%"
	return Row{
		"display_name": user["display_name"], "invite_code": code, "invite_link": inviteLink,
		"direct_invites": integer(summary["direct_invites"]),
		"team_invites":   integer(summary["team_invites"]),
		"available":      FormatMoney(integer(summary["available"])), "withdrawn": FormatMoney(integer(summary["withdrawn"])),
		"pending": FormatMoney(integer(summary["pending"])), "search_reward": FormatMoney(reward),
		"ad_commission_bps": bps, "ad_commission_rate": rate,
		"bot_username": username, "bot_name": botName, "enabled": boolean(config["affiliate_enabled"]),
	}, nil
}

// queueAffiliateAdCommission is called in the same transaction that activates
// an order. Only a directly invited buyer generates the advertised 30% payout.
func queueAffiliateAdCommission(tx *sql.Tx, buyerUserID, orderID, paidAmount int64) error {
	if buyerUserID < 1 || orderID < 1 || paidAmount < 1 {
		return nil
	}
	config, err := commerceConfig(tx)
	if err != nil || !boolean(config["affiliate_enabled"]) {
		return err
	}
	bps := integer(config["affiliate_ad_commission_bps"])
	if bps < 0 || bps > 5000 || paidAmount > moneyMax {
		return cErr(503, "邀请佣金配置或订单金额超出允许范围。")
	}
	if bps == 0 {
		return nil
	}
	inviter, err := cOne(tx, "SELECT inviter_user_id FROM ts_affiliate_relations WHERE invitee_user_id=?", buyerUserID)
	if err != nil || inviter == nil {
		return err
	}
	amount := paidAmount/10_000*bps + paidAmount%10_000*bps/10_000
	if amount < 1 {
		return nil
	}
	key := fmt.Sprintf("ad:%d:%d", orderID, integer(inviter["inviter_user_id"]))
	_, err = tx.Exec(`INSERT IGNORE INTO ts_affiliate_events
		(event_key,event_type,inviter_user_id,source_user_id,order_id,amount,status,created_at)
		VALUES(?,'ad',?,?,?,?,'pending',?)`,
		key, inviter["inviter_user_id"], buyerUserID, orderID, amount, now())
	return err
}

// reverseAffiliateAdCommission also handles orders refunded before settlement.
func reverseAffiliateAdCommission(tx *sql.Tx, orderID int64) error {
	event, err := cOne(tx, "SELECT * FROM ts_affiliate_events WHERE event_type='ad' AND order_id=? FOR UPDATE", orderID)
	if err != nil || event == nil || str(event["status"]) == "reversed" {
		return err
	}
	if str(event["status"]) == "settled" {
		if _, err = tx.Exec("UPDATE ts_affiliate_accounts SET available=available-?,updated_at=? WHERE user_id=?", integer(event["amount"]), now(), event["inviter_user_id"]); err != nil {
			return err
		}
	}
	_, err = tx.Exec("UPDATE ts_affiliate_events SET status='reversed',reversed_at=? WHERE id=? AND status IN ('pending','settled')", now(), event["id"])
	return err
}

// settleAffiliateEvents settles a bounded batch, aggregating by payee so a
// burst of searches does not take one account lock per event.
func (a *App) settleAffiliateEvents(ctx context.Context, limit int) error {
	if limit < 1 || limit > 5000 {
		limit = 1000
	}
	_, err := cTx(a, func(tx *sql.Tx) (Row, error) {
		rows, err := tx.QueryContext(ctx, `SELECT id,inviter_user_id,amount
			FROM ts_affiliate_events WHERE status='pending' ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return nil, err
		}
		type item struct{ id, user, amount int64 }
		items := make([]item, 0, limit)
		totals := make(map[int64]int64)
		for rows.Next() {
			var current item
			if err = rows.Scan(&current.id, &current.user, &current.amount); err != nil {
				rows.Close()
				return nil, err
			}
			items = append(items, current)
			totals[current.user] += current.amount
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err = rows.Close(); err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return Row{}, nil
		}
		users := make([]int64, 0, len(totals))
		for user := range totals {
			users = append(users, user)
		}
		sort.Slice(users, func(i, j int) bool { return users[i] < users[j] })
		for _, user := range users {
			if _, err = tx.Exec("INSERT IGNORE INTO ts_affiliate_accounts(user_id,available,withdrawn,updated_at) VALUES(?,0,0,?)", user, now()); err != nil {
				return nil, err
			}
			if _, err = tx.Exec("UPDATE ts_affiliate_accounts SET available=available+?,updated_at=? WHERE user_id=?", totals[user], now(), user); err != nil {
				return nil, err
			}
		}
		ids := make([]any, 0, len(items))
		marks := make([]string, 0, len(items))
		for _, current := range items {
			ids, marks = append(ids, current.id), append(marks, "?")
		}
		args := append([]any{now()}, ids...)
		_, err = tx.Exec("UPDATE ts_affiliate_events SET status='settled',settled_at=? WHERE id IN ("+strings.Join(marks, ",")+") AND status='pending'", args...)
		return Row{}, err
	})
	return err
}

// AffiliateSettlementOnce is exposed for maintenance commands and worker tests.
func (a *App) AffiliateSettlementOnce(ctx context.Context) error {
	return a.settleAffiliateEvents(ctx, 1000)
}

func (a *App) RunAffiliateSettlement(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if err := a.AffiliateSettlementOnce(ctx); err != nil && ctx.Err() == nil {
			log.Print("affiliate settlement: 本轮奖励结算失败，将自动重试")
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
