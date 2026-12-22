package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type TelegramError struct {
	Code        int
	Description string
	RetryAfter  int
}

type botUpdateCredentialContextKey struct{}

type botUpdateCredential struct {
	botID   int64
	version string
	token   string
}

func withBotUpdateCredential(ctx context.Context, credential Row) context.Context {
	return context.WithValue(ctx, botUpdateCredentialContextKey{}, botUpdateCredential{
		botID:   botCredentialID(credential),
		version: str(credential["version"]),
		token:   str(credential["token"]),
	})
}

func (e *TelegramError) Error() string {
	return fmt.Sprintf("Telegram 请求失败（%d）：%s", e.Code, e.Description)
}
func (a *App) botCredentials() (Row, error) {
	r, e := one(a.DB, "SELECT value FROM ts_settings WHERE name='telegram_bot_credentials'")
	if e != nil {
		return nil, e
	}
	if r == nil {
		token := a.Env["telegram.token"]
		return Row{"token": token, "version": hash(token), "source": "environment", "bot": Row{}}, nil
	}
	c := decode(str(r["value"]))
	token, e := unseal(a.Root, ".bot-token.key", str(c["encrypted"]), "telegram_bot_credentials:"+str(c["version"]))
	if e != nil {
		return nil, &DomainError{Status: 503, Message: "机器人凭据无法读取，请恢复 .bot-token.key 或重新保存 Token。"}
	}
	return Row{"token": token, "version": c["version"], "source": "database", "bot": object(c["bot"]), "updated_at": c["updated_at"]}, nil
}
func (a *App) telegramRaw(ctx context.Context, token, method string, params Row) (any, error) {
	if token == "" {
		return nil, &DomainError{Status: 503, Message: "机器人尚未配置。"}
	}
	var body io.Reader
	ct := "application/json"
	if photo, ok := params["photo"].([]byte); ok {
		buf := &bytes.Buffer{}
		writer := multipart.NewWriter(buf)
		for k, v := range params {
			if k == "photo" {
				part, e := writer.CreateFormFile("photo", "verification.png")
				if e != nil {
					return nil, e
				}
				if _, e = part.Write(photo); e != nil {
					return nil, e
				}
			} else {
				value := str(v)
				switch v.(type) {
				case map[string]any, []any, []Row, [][]Row:
					value = encode(v)
				}
				if e := writer.WriteField(k, value); e != nil {
					return nil, e
				}
			}
		}
		if e := writer.Close(); e != nil {
			return nil, e
		}
		body = buf
		ct = writer.FormDataContentType()
	} else {
		b, e := json.Marshal(params)
		if e != nil {
			return nil, e
		}
		body = bytes.NewReader(b)
	}
	req, e := http.NewRequestWithContext(ctx, "POST", "https://api.telegram.org/bot"+token+"/"+method, body)
	if e != nil {
		return nil, errors.New("Telegram 请求无法创建。")
	}
	req.Header.Set("Content-Type", ct)
	res, e := a.HTTP.Do(req)
	if e != nil {
		return nil, errors.New("暂时无法连接 Telegram，请检查网络。")
	}
	defer res.Body.Close()
	d := json.NewDecoder(io.LimitReader(res.Body, 10<<20))
	d.UseNumber()
	v := Row{}
	if e = d.Decode(&v); e != nil {
		return nil, errors.New("Telegram 响应无效。")
	}
	if !boolean(v["ok"]) {
		return nil, &TelegramError{Code: int(integer(v["error_code"])), Description: clip(str(v["description"]), 250), RetryAfter: int(integer(object(v["parameters"])["retry_after"]))}
	}
	return v["result"], nil
}
func (a *App) Telegram(ctx context.Context, method string, params Row) (Row, error) {
	if a.TelegramCall != nil {
		return a.TelegramCall(ctx, method, params)
	}
	if pinned, ok := ctx.Value(botUpdateCredentialContextKey{}).(botUpdateCredential); ok {
		if pinned.botID <= 0 || pinned.token == "" || pinned.version == "" {
			return nil, catalogErr(409, "机器人配置已变更，请重新打开菜单。")
		}
		value, err := a.telegramRaw(ctx, pinned.token, method, params)
		if err != nil {
			return nil, err
		}
		if result, ok := value.(map[string]any); ok {
			return result, nil
		}
		return Row{"ok": value}, nil
	}
	c, e := a.botCredentials()
	if e != nil {
		return nil, e
	}
	v, e := a.telegramRaw(ctx, str(c["token"]), method, params)
	if e != nil {
		return nil, e
	}
	if m, ok := v.(map[string]any); ok {
		return m, nil
	}
	return Row{"ok": v}, nil
}
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		if n < 1 {
			return ""
		}
		return string(r[:n-1]) + "…"
	}
	return s
}
func (a *App) sendText(ctx context.Context, chat int64, text string, extra Row) error {
	p := Row{"chat_id": chat, "text": text, "link_preview_options": Row{"is_disabled": true}}
	for k, v := range extra {
		p[k] = v
	}
	_, e := a.sendReply(ctx, "sendMessage", p)
	return e
}
func (a *App) sendReply(ctx context.Context, method string, p Row) (Row, error) {
	result, e := a.Telegram(ctx, method, p)
	var te *TelegramError
	if e != nil && p["reply_parameters"] != nil && errors.As(e, &te) && te.Code == 400 && (strings.Contains(strings.ToLower(te.Description), "message to be replied") || strings.Contains(strings.ToLower(te.Description), "reply message not found")) {
		copy := Row{}
		for k, v := range p {
			if k != "reply_parameters" {
				copy[k] = v
			}
		}
		return a.Telegram(ctx, method, copy)
	}
	return result, e
}
func replyContext(m Row) Row {
	out := Row{}
	if integer(m["message_id"]) > 0 {
		out["reply_parameters"] = Row{"message_id": m["message_id"], "allow_sending_without_reply": true}
	}
	if integer(m["message_thread_id"]) > 0 {
		out["message_thread_id"] = m["message_thread_id"]
	}
	return out
}
func (a *App) workerState(name string) Row {
	r, _ := one(a.DB, "SELECT payload FROM ts_go_worker_state WHERE name=?", name)
	return decode(str(r["payload"]))
}
func (a *App) setWorkerState(name string, values Row) {
	old := a.workerState(name)
	for k, v := range values {
		old[k] = v
	}
	s := encode(old)
	_, _ = a.DB.Exec("INSERT INTO ts_go_worker_state(name,payload,updated_at) VALUES(?,?,?) ON DUPLICATE KEY UPDATE payload=?,updated_at=?", name, s, now(), s, now())
}
func (a *App) botState() Row {
	c, e := a.botCredentials()
	if e != nil {
		return Row{"configured": true, "running": false, "state": "error", "last_error": e.Error(), "token": Row{"configured": true, "source": "database"}}
	}
	state := a.workerState("bot")
	bot := object(c["bot"])
	if integer(state["id"]) != botCredentialID(c) || str(state["credential_version"]) != str(c["version"]) {
		state = Row{}
	}
	for k, v := range bot {
		state[k] = v
	}
	state["configured"] = str(c["token"]) != ""
	state["token"] = Row{"configured": state["configured"], "source": c["source"], "updated_at": c["updated_at"]}
	delivery, deliveryErr := a.botDeliveryConfig()
	if deliveryErr == nil && (str(delivery["mode"]) == "webhook" || str(delivery["mode"]) == "setting" || str(delivery["mode"]) == "deleting" || str(delivery["mode"]) == "error") &&
		str(delivery["credential_version"]) == str(c["version"]) &&
		integer(delivery["bot_id"]) == botCredentialID(c) {
		state["mode"] = str(delivery["mode"])
	} else {
		switch str(state["mode"]) {
		case "webhook", "unknown":
		default:
			state["mode"] = "long_polling"
		}
	}
	receive := a.botReceiveHealth(state, time.Now())
	state["running"] = boolean(receive["process_running"])
	for k, v := range receive {
		state[k] = v
	}
	state["queue"] = a.botQueueStatus(botCredentialID(c))
	state["page_size"] = a.botPageSize()
	commandScopes := Row{}
	commands := []string{}
	for _, menu := range botCommandMenus() {
		commandScopes[menu.Scope] = menu.Commands
		if menu.Scope == "all_private_chats" {
			for _, command := range menu.Commands {
				commands = append(commands, "/"+command.Command)
			}
		}
	}
	state["commands"], state["command_scopes"] = commands, commandScopes
	return state
}
func waitContext(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// A rolling restart can bind HTTP before the previous worker finishes its
// shutdown. Keep the same lock file and never start consumers without it.
func acquireBotWorkerLock(ctx context.Context, f *os.File, timeout time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for first := true; waitCtx.Err() == nil; first = false {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if first {
			log.Printf("Telegram worker 仍持有运行锁，最多等待 %s 以完成交接。", timeout)
		}
		if !waitContext(waitCtx, 250*time.Millisecond) {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("等待 Telegram worker 释放运行锁超时：%w", waitCtx.Err())
}

func (a *App) RunBot(ctx context.Context) error {
	if e := os.MkdirAll(filepath.Join(a.Root, "runtime"), 0700); e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(a.Root, "runtime/bot.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	if e = acquireBotWorkerLock(ctx, f, 30*time.Second); e != nil {
		return e
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	queueDone := make(chan struct{})
	go func() {
		defer close(queueDone)
		backoff := time.Second
		for ctx.Err() == nil {
			panicked := runRecovered("telegram update queue", func() {
				a.RunBotUpdateQueue(ctx)
			})
			if ctx.Err() != nil {
				return
			}
			if panicked {
				log.Printf("Telegram update queue will restart in %s", backoff)
			} else {
				log.Printf("Telegram update queue exited unexpectedly; restarting in %s", backoff)
			}
			if !supervisorBackoff(ctx, backoff) {
				return
			}
			if backoff < 30*time.Second {
				backoff *= 2
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
			}
		}
	}()
	defer func() { <-queueDone }()
	groupCtx, stopGroups := context.WithCancel(ctx)
	groupDone := make(chan struct{})
	go func() {
		defer close(groupDone)
		a.RunGroupManagement(groupCtx)
	}()
	defer func() {
		stopGroups()
		<-groupDone
	}()
	announcementCtx, stopAnnouncements := context.WithCancel(ctx)
	announcementDone := make(chan struct{})
	go func() {
		defer close(announcementDone)
		a.runGroupAnnouncements(announcementCtx)
	}()
	defer func() {
		stopAnnouncements()
		<-announcementDone
	}()
	channelCtx, stopChannels := context.WithCancel(ctx)
	channelDone := make(chan struct{})
	go func() {
		defer close(channelDone)
		a.RunChannelNotices(channelCtx)
	}()
	defer func() {
		stopChannels()
		<-channelDone
	}()
	maintenanceCtx, stopMaintenance := context.WithCancel(ctx)
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		a.RunChatMetadataMaintenance(maintenanceCtx)
	}()
	defer func() {
		stopMaintenance()
		<-maintenanceDone
	}()
	version, blocked := "", ""
	commandsSynced := false
	var commandsRetryAt time.Time
	var offset int64
	var bot Row
	var remoteWebhookURL string
	var remoteWebhookLastErrorDate int64
	var webhookCheckedAt time.Time
	var checkedDeliverySignature string
	var blockedHeartbeatAt time.Time
	defer a.setWorkerState("bot", Row{"state": "stopped", "heartbeat": time.Now().Unix()})
	for ctx.Err() == nil {
		cred, e := a.botCredentials()
		if e != nil {
			a.setWorkerState("bot", Row{"state": "running", "mode": "unknown", "last_error": e.Error(), "receive_status": "unhealthy", "receive_error": "无法读取机器人凭据。", "heartbeat": time.Now().Unix(), "pid": os.Getpid()})
			if !waitContext(ctx, 5*time.Second) {
				break
			}
			continue
		}
		if str(cred["version"]) == blocked {
			if time.Since(blockedHeartbeatAt) >= 15*time.Second {
				a.setWorkerState("bot", Row{"state": "waiting", "mode": "unknown", "receive_status": "receive_paused", "receive_error": "Bot Token 格式无效，请在后台重新保存配置。", "heartbeat": time.Now().Unix(), "pid": os.Getpid()})
				blockedHeartbeatAt = time.Now()
			}
			if !waitContext(ctx, time.Second) {
				break
			}
			continue
		}
		if version != str(cred["version"]) {
			token := str(cred["token"])
			if !regexp.MustCompile(`^\d+:[A-Za-z0-9_-]+$`).MatchString(token) {
				a.setWorkerState("bot", Row{
					"id": botCredentialID(cred), "credential_version": cred["version"],
					"state": "waiting", "mode": "unknown", "last_error": "请在后台保存 Bot Token。",
					"receive_status": "unhealthy", "receive_error": "Bot Token 格式无效，请在后台重新保存配置。",
					"heartbeat": time.Now().Unix(), "pid": os.Getpid(),
				})
				blocked = str(cred["version"])
				blockedHeartbeatAt = time.Now()
				continue
			}
			bot, e = a.Telegram(ctx, "getMe", Row{})
			var hook Row
			if e == nil {
				hook, e = a.Telegram(ctx, "getWebhookInfo", Row{})
			}
			if e != nil {
				a.setWorkerState("bot", Row{
					"id": botCredentialID(cred), "credential_version": cred["version"],
					"state": "running", "mode": "unknown", "last_error": "无法连接机器人，请检查 Token 与网络。",
					"receive_status": "unhealthy", "receive_error": "无法连接 Telegram 或读取 Webhook 状态。",
					"heartbeat": time.Now().Unix(), "pid": os.Getpid(),
				})
				if !waitContext(ctx, 5*time.Second) {
					break
				}
				continue
			}
			remoteWebhookURL = str(hook["url"])
			remoteWebhookLastErrorDate = integer(hook["last_error_date"])
			webhookCheckedAt = time.Now()
			checkedDeliverySignature = ""
			state := a.workerState("bot")
			offset = 0
			if integer(state["id"]) == integer(bot["id"]) {
				offset = integer(state["offset"])
			} else if b, err := os.ReadFile(filepath.Join(a.Root, "runtime/bot.json")); err == nil {
				old := decode(string(b))
				if integer(old["id"]) == integer(bot["id"]) {
					offset = integer(old["offset"])
				}
			}
			version = str(cred["version"])
			commandsSynced, commandsRetryAt = false, time.Time{}
			a.setWorkerState("bot", Row{
				"id": bot["id"], "username": bot["username"], "name": bot["first_name"], "credential_version": version,
				"checked_at": now(), "can_join_groups": bot["can_join_groups"], "can_read_all_group_messages": bot["can_read_all_group_messages"],
				"commands_state": "pending", "commands_error": nil, "commands_synced_at": nil, "commands_retry_at": nil,
				"state": "running", "heartbeat": time.Now().Unix(), "pid": os.Getpid(),
				"receive_status": "checking", "receive_error": nil, "last_poll_success_at": nil,
				"webhook_verified": false, "webhook_last_error_date": remoteWebhookLastErrorDate,
			})
		}
		delivery, deliveryErr := a.botDeliveryConfig()
		if deliveryErr != nil {
			a.setWorkerState("bot", Row{"state": "running", "mode": "unknown", "last_error": "无法读取机器人接收模式，已暂停更新拉取。", "receive_status": "unhealthy", "receive_error": "无法读取本地 Telegram 接收模式配置。", "heartbeat": time.Now().Unix(), "pid": os.Getpid()})
			if !waitContext(ctx, time.Second) {
				break
			}
			continue
		}
		deliverySignature := str(delivery["mode"]) + "|" + str(delivery["revision"]) + "|" + str(delivery["updated_at"])
		hookCheckErr := error(nil)
		if checkedDeliverySignature != deliverySignature || time.Since(webhookCheckedAt) >= 30*time.Second {
			hookCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			hook, hookErr := a.Telegram(hookCtx, "getWebhookInfo", Row{})
			cancel()
			if hookErr != nil {
				hookCheckErr = hookErr
				webhookCheckedAt = time.Now()
				checkedDeliverySignature = deliverySignature
			} else {
				remoteWebhookURL = str(hook["url"])
				remoteWebhookLastErrorDate = integer(hook["last_error_date"])
				webhookCheckedAt = time.Now()
				checkedDeliverySignature = deliverySignature
			}
		}
		pollingAllowed := hookCheckErr == nil && botDeliveryAllowsPolling(delivery, cred, bot, Row{"url": remoteWebhookURL})
		if !commandsSynced && !time.Now().Before(commandsRetryAt) {
			syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := a.syncBotCommands(syncCtx)
			cancel()
			if err != nil {
				delay := 30 * time.Second
				var te *TelegramError
				if errors.As(err, &te) && time.Duration(te.RetryAfter)*time.Second > delay {
					delay = time.Duration(te.RetryAfter) * time.Second
				}
				commandsRetryAt = time.Now().Add(delay)
				a.setWorkerState("bot", Row{"commands_state": "retrying", "commands_error": err.Error(), "commands_retry_at": commandsRetryAt.In(location).Format("2006-01-02 15:04:05")})
				log.Print("Bot command menus or administrator permission suggestions could not be synchronized; retry scheduled")
			} else {
				commandsSynced = true
				a.setWorkerState("bot", Row{"commands_state": "synced", "commands_error": nil, "commands_synced_at": now(), "commands_retry_at": nil})
			}
		}
		if !pollingAllowed {
			lastError := ""
			receiveStatus := "receive_paused"
			receiveError := ""
			webhookVerified := false
			if hookCheckErr != nil {
				lastError = "无法确认 Telegram 当前接收模式，已暂停更新拉取。"
				receiveStatus = "unhealthy"
				receiveError = lastError
			} else if str(delivery["mode"]) != "webhook" ||
				!botDeliveryMatchesBot(delivery, cred, bot) ||
				remoteWebhookURL != str(delivery["url"]) {
				lastError = botDeliveryPollingConflict(delivery, cred, bot, Row{"url": remoteWebhookURL})
				receiveError = lastError
			} else {
				receiveStatus = "webhook_ready"
				webhookVerified = true
			}
			mode := str(delivery["mode"])
			if mode == "" {
				mode = "long_polling"
			}
			if hookCheckErr != nil {
				mode = "unknown"
			} else if remoteWebhookURL != "" {
				mode = "webhook"
			}
			a.setWorkerState("bot", Row{
				"state": "running", "mode": mode, "heartbeat": time.Now().Unix(), "offset": offset,
				"last_error": lastError, "receive_status": receiveStatus, "receive_error": receiveError,
				"webhook_verified": webhookVerified, "webhook_last_error_date": remoteWebhookLastErrorDate, "pid": os.Getpid(),
			})
			a.cleanupBotMessages(ctx, integer(bot["id"]), 0, 8)
			if !waitContext(ctx, 5*time.Second) {
				break
			}
			continue
		}
		a.cleanupBotMessages(ctx, integer(bot["id"]), 0, 8)
		a.setWorkerState("bot", Row{
			"state": "running", "mode": "long_polling", "heartbeat": time.Now().Unix(), "offset": offset,
			"last_error": nil, "receive_status": "polling_waiting", "receive_error": nil,
			"webhook_verified": false, "webhook_last_error_date": remoteWebhookLastErrorDate, "pid": os.Getpid(),
		})
		a.botPollingMu.Lock()
		delivery, deliveryErr = a.botDeliveryConfig()
		if deliveryErr != nil {
			a.botPollingMu.Unlock()
			a.setWorkerState("bot", Row{"state": "running", "mode": "unknown", "last_error": "无法读取机器人接收模式，已暂停更新拉取。", "receive_status": "unhealthy", "receive_error": "无法读取本地 Telegram 接收模式配置。", "heartbeat": time.Now().Unix(), "pid": os.Getpid()})
			if !waitContext(ctx, time.Second) {
				break
			}
			continue
		}
		if !botDeliveryAllowsPolling(delivery, cred, bot, Row{"url": remoteWebhookURL}) {
			a.botPollingMu.Unlock()
			if !waitContext(ctx, time.Second) {
				break
			}
			continue
		}
		result, e := a.telegramRaw(ctx, str(cred["token"]), "getUpdates", Row{"offset": offset, "timeout": 5, "allowed_updates": botAllowedUpdates})
		if ctx.Err() != nil {
			a.botPollingMu.Unlock()
			break
		}
		if e != nil {
			a.botPollingMu.Unlock()
			var te *TelegramError
			delay := 3 * time.Second
			specialConflict := false
			if errors.As(e, &te) {
				if te.Code == 401 || te.Code == 404 || te.Code == 409 {
					if te.Code != 409 {
						blocked = version
					} else {
						specialConflict = true
						webhookCheckedAt = time.Time{}
						checkedDeliverySignature = ""
						a.setWorkerState("bot", Row{"state": "running", "last_error": "Telegram 拒绝长轮询，可能仍配置有 Webhook；请在后台检查接收模式。", "receive_status": "unhealthy", "receive_error": "Telegram 拒绝了 getUpdates 请求，接收可能与 Webhook 冲突。", "heartbeat": time.Now().Unix(), "pid": os.Getpid()})
					}
				}
				if te.RetryAfter > 0 {
					delay = time.Duration(te.RetryAfter) * time.Second
				}
			}
			if !errors.Is(e, context.Canceled) && !specialConflict {
				a.setWorkerState("bot", Row{"state": "running", "last_error": "轮询失败，正在等待重试或新的机器人配置。", "receive_status": "unhealthy", "receive_error": "Telegram 长轮询请求失败，系统正在重试。", "heartbeat": time.Now().Unix(), "pid": os.Getpid()})
			}
			if !waitContext(ctx, delay) {
				break
			}
			continue
		}
		current, err := a.botCredentials()
		if err != nil || str(current["version"]) != version {
			a.botPollingMu.Unlock()
			continue
		}
		queueErr := error(nil)
		nextOffset := offset
		for _, value := range array(result) {
			u := object(value)
			updateID := integer(u["update_id"])
			if updateID <= 0 {
				queueErr = errors.New("Telegram 更新缺少编号")
				break
			}
			if err = a.enqueueBotUpdate(ctx, u, bot, version); err != nil {
				queueErr = err
				break
			}
			if updateID >= nextOffset {
				nextOffset = updateID + 1
			}
		}
		if queueErr == nil {
			offset = nextOffset
			a.setWorkerState("bot", Row{
				"state": "running", "mode": "long_polling", "offset": offset, "last_update_at": now(),
				"last_poll_success_at": now(), "receive_status": "polling_healthy", "receive_error": nil,
				"last_error": nil, "heartbeat": time.Now().Unix(), "pid": os.Getpid(),
			})
		}
		a.botPollingMu.Unlock()
		if queueErr != nil {
			a.setWorkerState("bot", Row{
				"state": "running", "mode": "long_polling", "receive_status": "unhealthy",
				"receive_error": "Telegram 更新暂时无法写入本地队列；游标保持不变并等待重放。",
				"heartbeat":     time.Now().Unix(), "pid": os.Getpid(),
			})
			log.Printf("Bot updates could not be persisted (%T); polling offset held for replay", queueErr)
			if !waitContext(ctx, time.Second) {
				break
			}
		}
	}
	return nil
}
func (a *App) processBotUpdate(ctx context.Context, u, bot Row) error {
	updateID := integer(u["update_id"])
	done, err := oneContext(ctx, a.DB, "SELECT state FROM ts_bot_updates WHERE bot_id=? AND update_id=?", bot["id"], updateID)
	if err != nil {
		return err
	}
	// Legacy PHP records ignored updates as terminal; replaying them can resend messages.
	if state := str(done["state"]); state == "done" || state == "ignored" {
		return nil
	}
	_, err = a.DB.ExecContext(ctx, "INSERT INTO ts_bot_updates(bot_id,update_id,state,created_at) VALUES(?,?,'processing',?) ON DUPLICATE KEY UPDATE state='processing'", bot["id"], updateID, now())
	if err != nil {
		return err
	}
	if err = a.handleUpdate(ctx, u, bot); err != nil {
		var te *TelegramError
		if !errors.As(err, &te) || (te.Code != 400 && te.Code != 403) {
			return err
		}
	}
	_, err = a.DB.ExecContext(ctx, "UPDATE ts_bot_updates SET state='done',completed_at=? WHERE bot_id=? AND update_id=?", now(), bot["id"], updateID)
	return err
}
func iconCatalog(root string) Row {
	b, e := os.ReadFile(filepath.Join(root, "resources/icons/telegram-ios/catalog.json"))
	if e != nil {
		return Row{}
	}
	return decode(string(b))
}
func (a *App) iconHTML(name string) string {
	return telegramIconHTML(object(iconCatalog(a.Root)[name]))
}
func telegramIconHTML(v Row) string {
	if str(v["id"]) == "" {
		return ""
	}
	return `<tg-emoji emoji-id="` + escape(v["id"]) + `">` + escape(v["emoji"]) + `</tg-emoji>`
}
func (a *App) iconButton(name string, b Row) Row {
	v := object(iconCatalog(a.Root)[name])
	if str(v["id"]) != "" {
		b["icon_custom_emoji_id"] = str(v["id"])
	}
	return b
}
func (a *App) setting(name, def string) string {
	r, e := one(a.DB, "SELECT value FROM ts_settings WHERE name=?", name)
	if e != nil || r == nil {
		return def
	}
	return str(r["value"])
}
func (a *App) botPageSize() int64 {
	v, _ := strconv.ParseInt(a.setting("bot_page_size", "12"), 10, 64)
	if v < 1 || v > 30 {
		return 12
	}
	return v
}
