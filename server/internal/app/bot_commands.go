package app

import (
	"context"
	"fmt"
	"slices"
)

type botCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type botCommandMenu struct {
	Scope        string
	LanguageCode string
	Commands     []botCommand
}

func botGroupAdminCommands() []botCommand {
	return []botCommand{
		{"groupsettings", "查看本群安全设置"},
		{"captcha", "设置本群搜索验证"},
		{"maxlength", "设置群消息字数上限"},
		{"joinverify", "设置新人入群验证"},
		{"welcome", "开启或关闭新人欢迎语"},
		{"ads", "设置本群广告拦截"},
		{"adwords", "设置广告拦截关键词"},
		{"allowdomain", "设置允许发送的域名"},
		{"flood", "设置本群防刷屏"},
		{"media", "设置媒体消息拦截"},
		{"forwards", "设置转发消息拦截"},
		{"schedule", "配置本群定时群发"},
		{"autoreply", "配置本群关键词回复"},
	}
}

func botCommandMenus() []botCommandMenu {
	start := []botCommand{{"start", "开始使用"}}
	group := []botCommand{
		{"start", "开始菜单"},
		{"add", "收录当前群组"},
		{"update", "更新当前群组"},
	}
	menus := make([]botCommandMenu, 0, 8)
	for _, language := range []string{"", "zh"} {
		for _, scope := range []string{"default", "all_private_chats", "all_group_chats", "all_chat_administrators"} {
			// Keep private navigation compact, while replacing both group
			// scopes so an old administrator-specific menu cannot hide commands.
			commands := start
			if scope == "all_private_chats" {
				// Private /add opens the reply-based submission flow. Group
				// /add retains its separate role-checked group indexing flow.
				commands = []botCommand{
					{"start", "开始使用"},
					{"add", "提交收录"},
					{"my", "个人中心"},
				}
			}
			if scope == "all_group_chats" || scope == "all_chat_administrators" {
				commands = group
			}
			if scope == "all_chat_administrators" {
				commands = append(slices.Clone(group), botCommand{"schedule", "配置本群定时群发"}, botCommand{"autoreply", "配置本群关键词回复"})
			}
			menus = append(menus, botCommandMenu{Scope: scope, LanguageCode: language, Commands: commands})
		}
	}
	return menus
}

func botGroupAdminCommand(command string) bool {
	return slices.ContainsFunc(botGroupAdminCommands(), func(c botCommand) bool { return c.Command == command })
}

// Telegram command scopes only change the menu. Always enforce the chat
// boundary again for manually typed commands, before any input state machine.
// Group administrator commands still require GroupCommand's live role check.
func botCommandAllowed(command, chatType string) bool {
	if command == "" {
		return true
	}
	switch chatType {
	case "private":
		return command == "start" || slices.Contains([]string{
			"search", "discover", "add", "my", "account", "wallet", "recharge",
			"ads", "cancel", "login", "help",
		}, command)
	case "group", "supergroup":
		return command == "start" || slices.Contains([]string{"search", "discover", "help"}, command)
	default:
		return false
	}
}

func (a *App) syncBotCommands(ctx context.Context) error {
	for _, menu := range botCommandMenus() {
		result, err := a.Telegram(ctx, "setMyCommands", Row{
			"scope": Row{"type": menu.Scope}, "language_code": menu.LanguageCode, "commands": menu.Commands,
		})
		if err != nil {
			return fmt.Errorf("同步命令菜单 %s（%s）失败：%w", menu.Scope, menu.LanguageCode, err)
		}
		if !boolean(result["ok"]) {
			return fmt.Errorf("同步命令菜单 %s（%s）未获确认", menu.Scope, menu.LanguageCode)
		}
	}
	return a.syncBotAdministratorRights(ctx)
}

const botAddHelp = "提交 Telegram 资源\n\n回复收录提示，每行一个链接，一次最多 20 条。支持 @用户名、Telegram 公开链接和私人邀请混合提交。系统自动读取标题、人数并识别类型，逐条去重并汇总结果。私人邀请链接免审收录，可在公开搜索中展示。请仅提交你有权公开分享的邀请。"

const botPrivateHelp = "私聊中直接发送关键词即可搜索全部资源，并按分类筛选结果。下方菜单可管理账户、提交记录、余额和广告。搜索结果按钮仅限本人操作，有效期 2 小时。"

const botGroupHelp = "群内直接发送关键词即可搜索群组、频道和帖子，并按分类筛选。翻页和筛选仅限发起搜索的人操作，有效期 2 小时；搜索结果会回复对应关键词消息。"
