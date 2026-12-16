package app

import (
	"context"
	"strings"
	"testing"
)

func TestPersonalGroupPrivatePanelMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	ctx := context.Background()
	const botID, actor, chatID = int64(3012000), int64(3012100), int64(-1003012300)
	const public = "https://t.me/personalgroup"
	resource := Row{"title": "<群组>", "url": public, "url_hash": hash(public), "type": "group", "status": "published", "owner_id": 42}
	resource["id"] = seedCatalogKeywordResource(t, a, resource, false)
	chat := Row{"id": chatID, "type": "supergroup", "username": "PersonalGroup", "title": "群组"}
	s := Row{"id": strings.Repeat("b", 24), "revision": 12345, "user_id": 42, "bot_id": botID, "chat_id": actor, "telegram_user_id": actor, "state": "personal_detail"}
	p := Row{}
	role, calls := "member", 0
	a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		calls++
		switch method {
		case "getChat":
			if str(params["chat_id"]) != "@personalgroup" && integer(params["chat_id"]) != chatID {
				t.Fatal("untrusted getChat target")
			}
			return chat, nil
		case "getChatMember":
			if integer(params["chat_id"]) != chatID {
				t.Fatal("membership checked in incorrect chat")
			}
			if integer(params["user_id"]) == botID {
				return fullGroupBotMember(Row{"id": botID}, "administrator"), nil
			}
			if integer(params["user_id"]) != actor {
				t.Fatal("wrong member")
			}
			return Row{"status": role}, nil
		}
		t.Fatal("unexpected Telegram call", method)
		return nil, nil
	}
	act := func(action string) error { return a.personalGroupAction(ctx, s, p, resource, action) }
	if err := act("mygroup"); err == nil || str(s["state"]) != "personal_detail" {
		t.Fatal("catalog submitter bypassed management role check")
	}
	role = "administrator"
	if err := act("mygroup"); err != nil {
		t.Fatal(err)
	}
	read := func() Row {
		t.Helper()
		row, err := one(a.DB, "SELECT * FROM ts_bot_groups WHERE bot_id=? AND chat_id=?", botID, chatID)
		if err != nil || row == nil {
			t.Fatal("missing group", err)
		}
		return row
	}
	before := calls
	text, buttons, err := a.personalGroupView(s, p, resource)
	if err != nil || calls != before || !strings.Contains(text, "&lt;群组&gt;") || len(buttons) == 0 {
		t.Fatal("private panel failed to render", err, text)
	}
	for _, row := range buttons {
		for _, b := range row {
			data := str(b["callback_data"])
			if len(data) > 64 || !botCommerceCallbackPattern.MatchString(data) || strings.Contains(data, str(chatID)) || str(b["icon_custom_emoji_id"]) == "" {
				t.Fatal("unsafe private callback", data)
			}
		}
	}
	role = "member"
	if err := act("mygroupsearch0"); err == nil || !groupSearchEnabled(read()) {
		t.Fatal("former admin could modify group")
	}
	role = "creator"
	chat["id"] = chatID - 1
	if err := act("mygroupsearch0"); err == nil || !groupSearchEnabled(read()) {
		t.Fatal("transferred username accepted stale button")
	}
	chat["id"] = chatID
	for _, action := range []string{"mygroupsearch0", "mygroupsearch0", "mygroupwelcome0", "mygroupadsboth"} {
		if err := act(action); err != nil {
			t.Fatal(action, err)
		}
	}
	if saved := read(); groupSearchEnabled(saved) || boolean(saved["welcome_enabled"]) || str(saved["ad_mode"]) != "strict" || integer(saved["updated_by"]) != actor {
		t.Fatal("explicit changes did not reach group settings")
	}
	if _, err := a.DB.Exec("UPDATE ts_resources SET owner_id=NULL WHERE id=?", resource["id"]); err != nil {
		t.Fatal(err)
	}
	if err := act("mygroupsearch1"); err == nil || groupSearchEnabled(read()) {
		t.Fatal("stale resource owner mutated settings")
	}
}

func TestPersonalGroupNumericBindingMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const link = "https://t.me/+SecretInviteKey"
	const chatID = int64(-1003199300)
	resource := Row{"id": 90, "url": link, "url_hash": hash(link), "type": "group", "status": "published"}
	calls := 0
	a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		calls++
		if method != "getChat" || integer(params["chat_id"]) != chatID {
			t.Fatal("private URL used to identify a chat")
		}
		return Row{"id": chatID, "type": "supergroup"}, nil
	}
	resolve := func() error {
		_, err := a.personalGroupChat(context.Background(), 2300, resource)
		return err
	}
	if err := resolve(); err == nil || calls != 0 || strings.Contains(err.Error(), "SecretInviteKey") {
		t.Fatal("private invite resolved without binding")
	}
	if _, err := a.DB.Exec("INSERT INTO ts_telegram_chat_resources(chat_id,resource_id,bound_url_hash,updated_at) VALUES(?,?,?,?)", chatID, resource["id"], hash("wrong"), now()); err != nil {
		t.Fatal(err)
	}
	if err := resolve(); err == nil || calls != 0 {
		t.Fatal("stale numeric binding accepted")
	}
	if _, err := a.DB.Exec("UPDATE ts_telegram_chat_resources SET bound_url_hash=? WHERE chat_id=?", hash(link), chatID); err != nil {
		t.Fatal(err)
	}
	if err := resolve(); err != nil || calls != 1 {
		t.Fatal("valid private chat binding rejected", err)
	}
}
