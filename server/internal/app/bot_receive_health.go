package app

import (
	"encoding/json"
	"sync"
	"time"
)

const botReceiveStaleAfter = 70 * time.Second

// Webhook receipt telemetry stays in-process so accepting an update does not
// add another serialized database write to the webhook hot path.
type botWebhookReceiptHealth struct {
	mu             sync.RWMutex
	credential     string
	lastReceivedAt time.Time
	accepted       uint64
}

type botWebhookReceiptSnapshot struct {
	credential     string
	lastReceivedAt time.Time
	accepted       uint64
}

func (h *botWebhookReceiptHealth) record(credential string, at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	h.mu.Lock()
	if credential != "" && credential != h.credential {
		h.credential = credential
		h.lastReceivedAt = time.Time{}
		h.accepted = 0
	}
	if at.After(h.lastReceivedAt) {
		h.lastReceivedAt = at
	}
	h.accepted++
	h.mu.Unlock()
}

func (h *botWebhookReceiptHealth) snapshot(credential string) botWebhookReceiptSnapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if credential != "" && h.credential != credential {
		return botWebhookReceiptSnapshot{credential: credential}
	}
	return botWebhookReceiptSnapshot{credential: h.credential, lastReceivedAt: h.lastReceivedAt, accepted: h.accepted}
}

func botWorkerTimestamp(value any) time.Time {
	switch v := value.(type) {
	case time.Time:
		return v
	case int:
		if v > 0 {
			return time.Unix(int64(v), 0)
		}
	case int64:
		if v > 0 {
			return time.Unix(v, 0)
		}
	case float64:
		if v > 0 {
			return time.Unix(int64(v), 0)
		}
	case json.Number:
		if seconds, err := v.Int64(); err == nil && seconds > 0 {
			return time.Unix(seconds, 0)
		}
	case string:
		if v == "" {
			return time.Time{}
		}
		if parsed, err := time.ParseInLocation("2006-01-02 15:04:05", v, location); err == nil {
			return parsed
		}
		if parsed, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return parsed
		}
	}
	if seconds := integer(value); seconds > 0 {
		return time.Unix(seconds, 0)
	}
	return time.Time{}
}

// botReceiveHealth distinguishes the HTTP worker's liveness from its ability
// to receive Telegram updates. For webhooks, matching Telegram's remote URL is
// only configuration evidence; a successfully queued callback is reported
// separately as receipt evidence.
func (a *App) botReceiveHealth(worker Row, at time.Time) Row {
	if at.IsZero() {
		at = time.Now()
	}
	heartbeat := botWorkerTimestamp(worker["heartbeat"])
	processRunning := !heartbeat.IsZero() &&
		at.Sub(heartbeat) >= 0 &&
		at.Sub(heartbeat) < botReceiveStaleAfter &&
		str(worker["state"]) != "stopped"
	out := Row{
		"process_running":  processRunning,
		"receive_status":   "unknown",
		"receive_verified": false,
		"receive_error":    nil,
		"webhook_verified": false,
	}
	if !processRunning {
		out["receive_status"] = "worker_offline"
		out["receive_error"] = "机器人工作进程心跳已超时或未启动。"
		return out
	}

	mode := str(worker["mode"])
	switch mode {
	case "long_polling":
		lastPoll := botWorkerTimestamp(worker["last_poll_success_at"])
		if lastPoll.IsZero() {
			// Read the legacy marker during rolling upgrades. New writes use the
			// explicit last_poll_success_at field.
			lastPoll = botWorkerTimestamp(worker["last_update_at"])
		}
		if !lastPoll.IsZero() && at.Sub(lastPoll) >= 0 && at.Sub(lastPoll) < botReceiveStaleAfter {
			out["receive_status"] = "polling_healthy"
			out["receive_verified"] = true
			out["last_poll_success_at"] = lastPoll.In(location).Format("2006-01-02 15:04:05")
			return out
		}
		if lastPoll.IsZero() {
			out["receive_status"] = "polling_starting"
			if issue := str(worker["receive_error"]); issue != "" {
				out["receive_status"] = "unhealthy"
				out["receive_error"] = issue
			} else {
				out["receive_error"] = "尚未观察到成功的 Telegram 长轮询请求。"
			}
		} else {
			out["receive_status"] = "polling_stale"
			out["last_poll_success_at"] = lastPoll.In(location).Format("2006-01-02 15:04:05")
			out["receive_error"] = "Telegram 长轮询成功时间已过期。"
		}
		if issue := str(worker["receive_error"]); issue != "" {
			out["receive_error"] = issue
			if str(worker["receive_status"]) == "unhealthy" || str(worker["receive_status"]) == "paused" {
				out["receive_status"] = str(worker["receive_status"])
			}
		}
		return out

	case "webhook":
		snapshot := a.botWebhookReceipts.snapshot(str(worker["credential_version"]))
		verified := boolean(worker["webhook_verified"])
		out["webhook_verified"] = verified
		if !snapshot.lastReceivedAt.IsZero() {
			out["last_webhook_received_at"] = snapshot.lastReceivedAt.In(location).Format("2006-01-02 15:04:05")
			out["webhook_accepted_since_start"] = snapshot.accepted
		}
		if issue := str(worker["receive_error"]); issue != "" {
			out["receive_status"] = "unhealthy"
			out["receive_error"] = issue
			return out
		}
		if !verified {
			out["receive_status"] = "webhook_unverified"
			out["receive_error"] = "尚未确认 Telegram 当前 Webhook 地址与本地配置一致。"
			return out
		}
		remoteErrorAt := time.Unix(integer(worker["webhook_last_error_date"]), 0)
		workerCheckedAt := botWorkerTimestamp(worker["checked_at"])
		errorObservedThisRun := remoteErrorAt.Unix() > 0 &&
			(workerCheckedAt.IsZero() || remoteErrorAt.After(workerCheckedAt))
		if errorObservedThisRun && (snapshot.lastReceivedAt.IsZero() || remoteErrorAt.After(snapshot.lastReceivedAt)) {
			out["receive_status"] = "unhealthy"
			out["receive_error"] = "Telegram 报告 Webhook 投递错误，且之后尚未观察到成功回调。"
			return out
		}
		if snapshot.lastReceivedAt.IsZero() {
			out["receive_status"] = "webhook_ready"
			out["receive_error"] = "Webhook 配置已核验，当前进程尚未观察到成功入队的回调。"
			return out
		}
		out["receive_status"] = "webhook_healthy"
		out["receive_verified"] = true
		return out

	default:
		if status := str(worker["receive_status"]); status == "unhealthy" || status == "paused" {
			out["receive_status"] = status
		} else {
			out["receive_status"] = "receive_paused"
		}
		if issue := str(worker["receive_error"]); issue != "" {
			out["receive_error"] = issue
		} else {
			out["receive_error"] = "机器人进程仍在运行，但 Telegram 更新接收尚未启用或已暂停。"
		}
		return out
	}
}
