package app

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBotCommandMenusSeparateChatRoles(t *testing.T) {
	scopes := map[string]map[string]string{}
	for _, menu := range botCommandMenus() {
		scopeKey := menu.Scope + ":" + menu.LanguageCode
		if _, duplicate := scopes[scopeKey]; duplicate {
			t.Fatal("duplicate scope", scopeKey)
		}
		commands := map[string]string{}
		for _, command := range menu.Commands {
			if _, duplicate := commands[command.Command]; duplicate {
				t.Fatal("duplicate command", scopeKey, command.Command)
			}
			if !regexp.MustCompile(`^[a-z0-9_]{1,32}$`).MatchString(command.Command) || utf8.RuneCountInString(command.Description) < 1 || utf8.RuneCountInString(command.Description) > 256 {
				t.Fatal("invalid Telegram command", command)
			}
			commands[command.Command] = command.Description
		}
		if len(commands) == 0 || len(commands) > 100 {
			t.Fatal("invalid command count", scopeKey)
		}
		scopes[scopeKey] = commands
	}
	if len(scopes) != 8 {
		t.Fatal("missing global or Chinese-language chat role scopes")
	}
	for _, language := range []string{"", "zh"} {
		for _, scope := range []string{"default", "all_private_chats", "all_group_chats", "all_chat_administrators"} {
			scopeKey := scope + ":" + language
			commands := scopes[scopeKey]
			if scope == "all_group_chats" || scope == "all_chat_administrators" {
				want := 3
				if scope == "all_chat_administrators" {
					want = 5
					if commands["schedule"] == "" || commands["autoreply"] == "" {
						t.Fatalf("group admins lack automation commands: %#v", commands)
					}
				}
				if len(commands) != want || commands["start"] != "开始菜单" || commands["add"] != "收录当前群组" || commands["update"] != "更新当前群组" {
					t.Fatalf("incorrect Telegram group scope %q: %#v", scopeKey, commands)
				}
			} else if scope == "all_private_chats" {
				if len(commands) != 3 || commands["start"] != "开始使用" || commands["add"] != "提交收录" || commands["my"] != "个人中心" {
					t.Fatalf("incorrect private command scope: %#v", commands)
				}
			} else if len(commands) != 1 || commands["start"] != "开始使用" {
				t.Fatalf("Telegram default scope must show only /start: %#v", commands)
			}
			for command, description := range commands {
				if command == "bd" || strings.Contains(description, "绑定当前群组") {
					t.Fatal("group binding must not appear in any command menu")
				}
				for _, forbidden := range []string{"http", "https", "网站", "域名", "网址", "domain", "t.me"} {
					if strings.Contains(strings.ToLower(description), forbidden) {
						t.Fatalf("command menu exposed website information %q", forbidden)
					}
				}
			}
		}
	}
	for _, command := range []string{"search", "discover", "account", "wallet", "recharge", "ads", "cancel", "login", "help"} {
		if !botCommandAllowed(command, "private") {
			t.Fatalf("hiding a command disabled its private handler: %s", command)
		}
		for _, shownMenu := range botCommandMenus() {
			for _, shown := range shownMenu.Commands {
				if shown.Command == command {
					t.Fatalf("hidden command remains visible: %s", command)
				}
			}
		}
	}
	if !botCommandAllowed("add", "private") {
		t.Fatal("private /add handler is disabled")
	}
	for _, command := range []string{"search", "discover", "help"} {
		if !botCommandAllowed(command, "group") || !botCommandAllowed(command, "supergroup") {
			t.Fatalf("hiding a command disabled its group handler: %s", command)
		}
	}
	for _, command := range botGroupAdminCommands() {
		// /ads is also the private advertising purchase entry point. Its
		// group meaning must still go through the role-checked dispatcher.
		if botCommandAllowed(command.Command, "private") != (command.Command == "ads") {
			t.Fatalf("unexpected private behavior for group-management command: %s", command.Command)
		}
		if !botGroupAdminCommand(command.Command) || botCommandAllowed(command.Command, "group") || botCommandAllowed(command.Command, "supergroup") {
			t.Fatalf("group-management command bypassed the role-checked handler: %s", command.Command)
		}
	}
}

func TestBotCommandSynchronizationPayloadAndRecovery(t *testing.T) {
	a := &App{}
	failure := &TelegramError{Code: 429, RetryAfter: 60, Description: "fixture rate limit"}
	fail := true
	calls := []Row{}
	a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		if method != "setMyCommands" && method != "setMyDefaultAdministratorRights" {
			t.Fatal("unexpected Telegram mutation", method)
		}
		calls = append(calls, decode(encode(params)))
		if fail && str(object(params["scope"])["type"]) == "all_group_chats" {
			return nil, failure
		}
		return Row{"ok": true}, nil
	}
	if err := a.syncBotCommands(context.Background()); !errors.Is(err, failure) || !strings.Contains(err.Error(), "all_group_chats") {
		t.Fatal("scope failure must remain observable and preserve retry metadata", err)
	}
	if len(calls) != 3 {
		t.Fatal("synchronization should stop on a rejected API request")
	}
	fail, calls = false, nil
	if err := a.syncBotCommands(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 10 {
		t.Fatal("retry must converge all command scopes and both administrator permission suggestions")
	}
	for i, menu := range botCommandMenus() {
		commands := rowsOf(calls[i]["commands"])
		if str(object(calls[i]["scope"])["type"]) != menu.Scope || len(commands) != len(menu.Commands) ||
			str(calls[i]["language_code"]) != menu.LanguageCode {
			t.Fatal("invalid scope registration payload", calls[i])
		}
		for j, expected := range menu.Commands {
			if str(commands[j]["command"]) != expected.Command || str(commands[j]["description"]) != expected.Description {
				t.Fatal("registered commands or descriptions differ from the scoped menu", calls[i])
			}
		}
	}
	for i, params := range calls[8:] {
		if boolean(params["for_channels"]) != (i == 1) || encode(params["rights"]) != encode(botDefaultAdministratorRights(i == 1)) {
			t.Fatal("invalid default administrator permission payload", params)
		}
	}
	a.TelegramCall = func(context.Context, string, Row) (Row, error) { return Row{"ok": false}, nil }
	if err := a.syncBotCommands(context.Background()); err == nil {
		t.Fatal("unconfirmed registration was accepted")
	}
}

func TestBotCommandSynchronizationRetriesAdministratorRights(t *testing.T) {
	a := &App{}
	failure := &TelegramError{Code: 429, RetryAfter: 53, Description: "fixture permission rate limit"}
	fail := true
	commands, rights := 0, 0
	a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		switch method {
		case "setMyCommands":
			commands++
		case "setMyDefaultAdministratorRights":
			rights++
			if fail && boolean(params["for_channels"]) {
				return nil, failure
			}
		default:
			t.Fatal("unexpected API call", method)
		}
		return Row{"ok": true}, nil
	}
	err := a.syncBotCommands(context.Background())
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "频道") || commands != 8 || rights != 2 {
		t.Fatal("default permissions failure must reach the startup/token-change retry mechanism", err, commands, rights)
	}
	fail, commands, rights = false, 0, 0
	if err = a.syncBotCommands(context.Background()); err != nil || commands != 8 || rights != 2 {
		t.Fatal("retry did not converge menus and administrator permission suggestions", err, commands, rights)
	}
}

func TestBotCommandServerChatBoundary(t *testing.T) {
	for _, kind := range []string{"group", "supergroup"} {
		for _, command := range []string{"add", "update", "bd", "my", "account", "wallet", "recharge", "cancel", "login", "groupsettings"} {
			if botCommandAllowed(command, kind) {
				t.Fatal("private or role-checked command accepted by the ordinary group dispatcher", command, kind)
			}
		}
		for _, command := range []string{"", "start", "search", "discover", "help"} {
			if !botCommandAllowed(command, kind) {
				t.Fatal("search or role-checked group command rejected", command, kind)
			}
		}
	}
	for _, command := range botGroupAdminCommands() {
		if botCommandAllowed(command.Command, "private") != (command.Command == "ads") {
			t.Fatal("private chat did not distinguish advertising purchases from group settings", command.Command)
		}
	}
	for _, command := range []string{"my", "account", "wallet", "recharge", "ads", "cancel", "login", "add", "search", "discover", "help", "start"} {
		if !botCommandAllowed(command, "private") {
			t.Fatal("hidden private command handler was disabled", command)
		}
	}
	for _, hiddenText := range []string{"/search", "/discover", "/add", "/account", "/wallet", "/login", "https://", "t.me/"} {
		if strings.Contains(botGroupHelp, hiddenText) || strings.Contains(botPrivateHelp, hiddenText) || strings.Contains(botAddHelp, hiddenText) {
			t.Fatal("help text exposes hidden command or website domain", hiddenText)
		}
	}
	if strings.Contains(botGroupHelp, "/") || strings.Contains(botPrivateHelp, "/") || strings.Contains(botAddHelp, "/") {
		t.Fatal("help text should describe actions without displaying slash commands")
	}
}

func TestBotPersonalViewsRejectGroupBeforeDatabaseAccess(t *testing.T) {
	a := &App{}
	calls := []string{}
	a.TelegramCall = func(_ context.Context, method string, params Row) (Row, error) {
		calls = append(calls, method)
		if method != "answerCallbackQuery" || !boolean(params["show_alert"]) {
			t.Fatal("personal data was sent outside private chat", method)
		}
		return Row{"ok": true}, nil
	}
	for _, chat := range []int64{-123, 0, 457} {
		from := Row{"id": int64(456)}
		if err := a.botStart(context.Background(), chat, from); err == nil {
			t.Fatal("private home accepted another chat")
		}
		session := Row{"telegram_user_id": from["id"], "user_id": 2, "chat_id": chat, "state": "home"}
		if _, _, err := a.botCommerceView(session); err == nil {
			t.Fatal("wallet rendered outside its owner chat")
		}
		if err := a.renderBotCommerce(context.Background(), session, false); err == nil {
			t.Fatal("wallet sent outside its owner chat")
		}
		cb := Row{"id": "scope-fixture", "from": from, "data": "m:legacy:mine", "message": Row{"chat": Row{"id": chat}}}
		if err := a.menuCallback(context.Background(), cb); err != nil {
			t.Fatal(err)
		}
		cb["data"] = "c:" + strings.Repeat("a", 24) + ":1:recharge"
		if err := a.botCommerceCallback(context.Background(), cb, 1); err == nil {
			t.Fatal("wallet callback accepted another chat")
		}
	}
	if len(calls) != 3 || slices.Contains(calls, "sendMessage") {
		t.Fatal("guarded calls should only answer menu callbacks")
	}
}
