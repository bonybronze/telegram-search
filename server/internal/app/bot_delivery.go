package app

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const botDeliverySetting = "telegram_bot_delivery"

var botAllowedUpdates = []string{
	"message", "edited_message", "channel_post", "edited_channel_post",
	"callback_query", "my_chat_member", "chat_member",
}

func (a *App) botDeliveryConfig() (Row, error) {
	record, err := one(a.DB, "SELECT value FROM ts_settings WHERE name=?", botDeliverySetting)
	if err != nil {
		return nil, err
	}
	config := Row{"mode": "long_polling", "status": "inactive", "max_connections": 20}
	if record != nil {
		config = catalogMerge(config, decode(str(record["value"])))
	}
	config["secret_configured"] = str(config["encrypted_secret"]) != ""
	return config, nil
}

func (a *App) saveBotDelivery(config Row) error {
	return a.saveSetting(botDeliverySetting, encode(config))
}

func (a *App) botDeliverySecret(config Row) (string, error) {
	if str(config["revision"]) == "" || str(config["encrypted_secret"]) == "" {
		return "", errors.New("Webhook 验证密钥尚未配置。")
	}
	return unseal(a.Root, ".bot-token.key", str(config["encrypted_secret"]), "telegram_webhook_secret:"+str(config["revision"]))
}

func webhookSuggestedURL(r *http.Request) string {
	if r == nil || !requestHTTPS(r) || r.Host == "" {
		return ""
	}
	return "https://" + r.Host + "/api/telegram/webhook"
}

func validateWebhookURL(raw, host string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Scheme != "https" || u.Opaque != "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.EscapedPath() != "/api/telegram/webhook" || u.Hostname() == "" {
		return "", &DomainError{Status: 422, Message: "Webhook 必须使用本站 HTTPS 地址，并以 /api/telegram/webhook 结尾。"}
	}
	port := u.Port()
	if port != "" && port != "443" {
		return "", &DomainError{Status: 422, Message: "Webhook HTTPS 地址须使用标准 443 端口。"}
	}
	expectedHost, _, err := net.SplitHostPort(host)
	if err != nil {
		expectedHost = host
	}
	if strings.Trim(expectedHost, "[]") == "" ||
		!strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), strings.TrimSuffix(strings.Trim(expectedHost, "[]"), ".")) {
		return "", &DomainError{Status: 422, Message: "Webhook 地址必须使用当前管理后台的同一域名。"}
	}
	u.Scheme = "https"
	canonicalHost := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if net.ParseIP(canonicalHost) != nil && strings.Contains(canonicalHost, ":") {
		canonicalHost = "[" + canonicalHost + "]"
	}
	u.Host = canonicalHost
	return u.String(), nil
}

func (a *App) deliveryTelegram(ctxRequest *http.Request, credential Row, method string, params Row) (Row, error) {
	ctx, cancel := context.WithTimeout(ctxRequest.Context(), 8*time.Second)
	defer cancel()
	if a.TelegramCall != nil {
		return a.TelegramCall(ctx, method, params)
	}
	value, err := a.telegramRaw(ctx, str(credential["token"]), method, params)
	if err != nil {
		return nil, err
	}
	if result, ok := value.(map[string]any); ok {
		return result, nil
	}
	return Row{"ok": value}, nil
}

func (a *App) botDeliveryStatus(r *http.Request) Row {
	config, err := a.botDeliveryConfig()
	if err != nil {
		return publicBotDeliveryState(Row{"mode": "long_polling", "status": "error", "last_error": "无法读取 Webhook 配置。"})
	}
	if url := webhookSuggestedURL(r); url != "" {
		config["suggested_url"] = url
	}
	if str(config["mode"]) == "" {
		config["mode"] = "long_polling"
	}
	workerState := a.botState()
	config["worker"] = Row{
		"running":                  workerState["running"],
		"mode":                     workerState["mode"],
		"receive_status":           workerState["receive_status"],
		"receive_verified":         workerState["receive_verified"],
		"receive_error":            workerState["receive_error"],
		"last_poll_success_at":     workerState["last_poll_success_at"],
		"last_webhook_received_at": workerState["last_webhook_received_at"],
		"webhook_verified":         workerState["webhook_verified"],
	}
	credential, credentialErr := a.botCredentials()
	if credentialErr != nil || str(credential["token"]) == "" {
		if str(config["mode"]) == "long_polling" {
			config["status"] = "inactive"
		}
		config["remote"] = nil
		config["queue"] = a.botQueueStatus(integer(config["bot_id"]))
		return publicBotDeliveryState(config)
	}
	botID := botCredentialID(credential)
	config["queue"] = a.botQueueStatus(botID)
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	remote, remoteErr := a.Telegram(ctx, "getWebhookInfo", Row{})
	if remoteErr != nil {
		config["remote"] = nil
		if str(config["mode"]) == "webhook" {
			config["status"] = "error"
			config["last_error"] = "暂时无法读取 Telegram Webhook 状态，请稍后刷新。"
		}
		return publicBotDeliveryState(config)
	}
	config["remote"] = projectBotWebhookRemote(remote)
	mode := str(config["mode"])
	matches := (integer(config["bot_id"]) == 0 || integer(config["bot_id"]) == botID) &&
		(str(config["credential_version"]) == "" || str(config["credential_version"]) == str(credential["version"]))
	if !matches {
		config["mode"] = "long_polling"
		config["status"] = "mismatch"
		config["last_error"] = "当前 Webhook 设置属于其他机器人凭据，请检查远端状态后重新配置。"
		if str(remote["url"]) == "" {
			config["status"] = "ready"
			delete(config, "last_error")
		}
		return publicBotDeliveryState(config)
	}
	switch {
	case mode == "webhook" && str(remote["url"]) == str(config["url"]) && str(remote["url"]) != "":
		config["status"] = "active"
	case mode == "webhook":
		config["status"] = "mismatch"
		config["last_error"] = "本地设置与 Telegram 当前 Webhook 地址不一致，请重新设置或删除后切回长轮询。"
	case mode == "setting":
		config["status"] = "setting"
	case mode == "deleting":
		config["status"] = "deleting"
	case mode == "error":
		config["status"] = "error"
	case str(remote["url"]) != "":
		config["status"] = "mismatch"
		config["last_error"] = "Telegram 当前已有 Webhook，但后台选择的是长轮询。为避免更新丢失，系统不会自动删除远端设置。"
	default:
		config["status"] = "ready"
	}
	return publicBotDeliveryState(config)
}

func botDeliveryMatchesBot(config, credential, bot Row) bool {
	botID := integer(bot["id"])
	if botID <= 0 {
		botID = botCredentialID(credential)
	}
	return botID > 0 &&
		(integer(config["bot_id"]) == 0 || integer(config["bot_id"]) == botID) &&
		(str(config["credential_version"]) == "" || str(config["credential_version"]) == str(credential["version"]))
}

func botDeliveryAllowsPolling(config, credential, bot, remote Row) bool {
	if str(remote["url"]) != "" {
		return false
	}
	if !botDeliveryMatchesBot(config, credential, bot) {
		// A previous bot's configuration must not prevent the newly configured
		// bot from starting, but an existing remote webhook always takes priority.
		return integer(config["bot_id"]) > 0 || str(config["credential_version"]) != ""
	}
	return str(config["mode"]) == "" || str(config["mode"]) == "long_polling"
}

func botDeliveryPollingConflict(config, credential, bot, remote Row) string {
	if str(remote["url"]) != "" {
		return "Telegram 当前仍配置有 Webhook；请在后台检查或删除远端 Webhook 后再使用长轮询。"
	}
	if botDeliveryMatchesBot(config, credential, bot) {
		return "Webhook 接收模式正在切换或需要检查，长轮询已暂停。"
	}
	return "当前机器人凭据与接收配置不匹配，已暂停长轮询。"
}

func projectBotWebhookRemote(remote Row) Row {
	if remote == nil {
		return nil
	}
	out := Row{}
	for _, key := range []string{"url", "pending_update_count", "last_error_date", "last_error_message", "max_connections", "ip_address"} {
		if value, ok := remote[key]; ok {
			out[key] = value
		}
	}
	return out
}

func publicBotDeliveryState(config Row) Row {
	out := Row{}
	for _, key := range []string{"mode", "status", "url", "suggested_url", "max_connections", "updated_at", "secret_configured", "remote", "queue", "worker", "last_error"} {
		if value, ok := config[key]; ok {
			out[key] = value
		}
	}
	return out
}

func (a *App) RegisterBotDelivery() {
	a.Handle("GET /admin/api/bot/webhook", "admin", "bot.read", false, func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !catalogReadable(id.Access, "bot", "webhook") {
			Fail(w, 403, "没有查看 Webhook 配置的字段权限。")
			return
		}
		JSON(w, a.botDeliveryStatus(r))
	})
	a.Handle("POST /admin/api/bot/webhook", "admin", "bot.webhook", true, func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if err := id.Access.CheckWrite("bot", Row{"webhook": true}); err != nil {
			Error(w, err)
			return
		}
		body, err := Body(r)
		if err != nil {
			Error(w, err)
			return
		}
		canonicalURL, err := validateWebhookURL(str(body["url"]), r.Host)
		if err != nil {
			Error(w, err)
			return
		}
		maxConnections := integer(body["max_connections"])
		if maxConnections == 0 {
			maxConnections = 20
		}
		if maxConnections < 1 || maxConnections > 100 {
			Fail(w, 422, "Webhook 并发连接数须为 1–100。")
			return
		}
		a.botDeliveryMu.Lock()
		defer a.botDeliveryMu.Unlock()
		credential, err := a.botCredentials()
		if err != nil || str(credential["token"]) == "" {
			Fail(w, 409, "请先验证并保存 Bot Token。")
			return
		}
		bot, err := a.deliveryTelegram(r, credential, "getMe", Row{})
		if err != nil || !boolean(bot["is_bot"]) {
			Fail(w, 409, "Bot Token 当前无法验证，请先检查机器人连接。")
			return
		}
		if storedID := botCredentialID(credential); storedID > 0 && storedID != integer(bot["id"]) {
			Fail(w, 409, "机器人凭据已变化，请刷新页面后重试。")
			return
		}
		old, err := a.botDeliveryConfig()
		if err != nil {
			Error(w, err)
			return
		}
		revision := randomHex(16)
		encryptedSecret := str(old["encrypted_secret"])
		if encryptedSecret == "" || str(old["credential_version"]) != str(credential["version"]) || integer(old["bot_id"]) != integer(bot["id"]) {
			secret := randomHex(32)
			encryptedSecret, err = seal(a.Root, ".bot-token.key", secret, "telegram_webhook_secret:"+revision)
			if err != nil {
				Error(w, err)
				return
			}
			old["revision"] = revision
		} else {
			revision = str(old["revision"])
		}
		config := Row{
			"mode": "setting", "status": "setting", "url": canonicalURL,
			"bot_id": integer(bot["id"]), "credential_version": credential["version"],
			"bot": bot, "revision": revision, "encrypted_secret": encryptedSecret,
			"max_connections": maxConnections, "updated_at": now(),
		}
		if err = a.saveBotDelivery(config); err != nil {
			Error(w, err)
			return
		}
		a.botPollingMu.Lock()
		defer a.botPollingMu.Unlock()
		secret, err := a.botDeliverySecret(config)
		if err != nil {
			config["mode"] = "error"
			config["status"] = "error"
			config["last_error"] = "Webhook 验证密钥不可用，请恢复服务器加密密钥后重试。"
			_ = a.saveBotDelivery(config)
			Fail(w, 503, "Webhook 验证密钥不可用，请恢复服务器加密密钥后重试。")
			return
		}
		_, setErr := a.deliveryTelegram(r, credential, "setWebhook", Row{
			"url": canonicalURL, "secret_token": secret, "max_connections": maxConnections,
			"allowed_updates": botAllowedUpdates, "drop_pending_updates": false,
		})
		if setErr != nil {
			config["mode"] = "error"
			config["status"] = "error"
			config["last_error"] = "Telegram 未确认 Webhook 设置成功。长轮询已暂停以避免冲突，请检查网络后重试。"
			_ = a.saveBotDelivery(config)
			Fail(w, 502, str(config["last_error"]))
			return
		}
		config["mode"], config["status"] = "webhook", "active"
		delete(config, "last_error")
		if err = a.saveBotDelivery(config); err != nil {
			Fail(w, 503, "Telegram 已启用 Webhook，但本地状态未能保存。请刷新状态并重试设置。")
			return
		}
		a.Audit(id.ID, "设置 Telegram Webhook", "已保存 HTTPS 回调配置，待处理消息未丢弃")
		JSON(w, publicBotDeliveryState(a.botDeliveryStatus(r)))
	})
	a.Handle("POST /admin/api/bot/webhook/delete", "admin", "bot.webhook", true, func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if err := id.Access.CheckWrite("bot", Row{"webhook": true}); err != nil {
			Error(w, err)
			return
		}
		if _, err := Body(r); err != nil {
			Error(w, err)
			return
		}
		a.botDeliveryMu.Lock()
		defer a.botDeliveryMu.Unlock()
		credential, err := a.botCredentials()
		if err != nil || str(credential["token"]) == "" {
			Fail(w, 409, "请先验证并保存 Bot Token。")
			return
		}
		bot, err := a.deliveryTelegram(r, credential, "getMe", Row{})
		if err != nil || !boolean(bot["is_bot"]) || botCredentialID(credential) > 0 && botCredentialID(credential) != integer(bot["id"]) {
			Fail(w, 409, "Bot Token 当前无法验证，请先检查机器人连接。")
			return
		}
		config, err := a.botDeliveryConfig()
		if err != nil {
			Error(w, err)
			return
		}
		config["mode"], config["status"] = "deleting", "deleting"
		config["bot_id"], config["credential_version"], config["bot"] = integer(bot["id"]), credential["version"], bot
		if err = a.saveBotDelivery(config); err != nil {
			Error(w, err)
			return
		}
		a.botPollingMu.Lock()
		defer a.botPollingMu.Unlock()
		_, deleteErr := a.deliveryTelegram(r, credential, "deleteWebhook", Row{"drop_pending_updates": false})
		if deleteErr != nil {
			config["mode"] = "error"
			config["status"] = "error"
			config["last_error"] = "Telegram 未确认删除 Webhook；长轮询仍暂停，请刷新状态后重试。"
			_ = a.saveBotDelivery(config)
			Fail(w, 502, str(config["last_error"]))
			return
		}
		config["mode"], config["status"] = "long_polling", "ready"
		config["updated_at"] = now()
		delete(config, "last_error")
		if err = a.saveBotDelivery(config); err != nil {
			Fail(w, 503, "Telegram Webhook 已删除，但本地状态未能保存。请刷新状态后重试。")
			return
		}
		a.Audit(id.ID, "删除 Telegram Webhook", "未丢弃待处理消息，已切回长轮询")
		JSON(w, publicBotDeliveryState(a.botDeliveryStatus(r)))
	})
}

func (a *App) RegisterTelegramWebhook() {
	a.Mux.HandleFunc("POST /api/telegram/webhook", func(w http.ResponseWriter, r *http.Request) {
		config, err := a.botDeliveryConfig()
		if err != nil {
			Fail(w, 503, "机器人暂时无法接收更新。")
			return
		}
		mode := str(config["mode"])
		if mode != "webhook" && mode != "setting" && mode != "deleting" && mode != "error" {
			Fail(w, 503, "机器人当前未启用 Webhook。")
			return
		}
		credential, err := a.botCredentials()
		if err != nil || str(credential["token"]) == "" ||
			str(config["credential_version"]) != str(credential["version"]) ||
			integer(config["bot_id"]) != botCredentialID(credential) {
			Fail(w, 503, "Webhook 凭据已变化，请从后台重新设置。")
			return
		}
		expected, err := a.botDeliverySecret(config)
		provided := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
		if err != nil || len(provided) == 0 || len(provided) != len(expected) ||
			subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			Fail(w, 401, "Webhook 请求验证失败。")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		update := Row{}
		if err := decoder.Decode(&update); err != nil || integer(update["update_id"]) <= 0 {
			Fail(w, 400, "Webhook 更新内容无效。")
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			Fail(w, 400, "Webhook 更新内容无效。")
			return
		}
		bot := object(config["bot"])
		if len(bot) == 0 {
			bot = object(credential["bot"])
		}
		bot = catalogMerge(bot, Row{"id": config["bot_id"]})
		if err := a.enqueueBotUpdate(r.Context(), update, bot, str(credential["version"])); err != nil {
			Fail(w, 503, "Webhook 消息暂时无法排队，Telegram 可以稍后重试。")
			return
		}
		a.botWebhookReceipts.record(str(credential["version"]), time.Now())
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(Row{"ok": true})
	})
}
