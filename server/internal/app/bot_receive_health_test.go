package app

import (
	"testing"
	"time"
)

func TestBotReceiveHealthSeparatesProcessAndLongPoll(t *testing.T) {
	a := &App{}
	now := time.Now().Truncate(time.Second)
	worker := decode(encode(Row{
		"state":                "running",
		"heartbeat":            now.Unix(),
		"mode":                 "long_polling",
		"last_poll_success_at": now.Add(-10 * time.Second).In(location).Format("2006-01-02 15:04:05"),
	}))
	health := a.botReceiveHealth(worker, now)
	if !boolean(health["process_running"]) || !boolean(health["receive_verified"]) ||
		str(health["receive_status"]) != "polling_healthy" {
		t.Fatalf("recent successful long poll should be independently healthy: %#v", health)
	}

	worker["last_poll_success_at"] = now.Add(-2 * botReceiveStaleAfter).In(location).Format("2006-01-02 15:04:05")
	health = a.botReceiveHealth(worker, now)
	if !boolean(health["process_running"]) || boolean(health["receive_verified"]) ||
		str(health["receive_status"]) != "polling_stale" {
		t.Fatalf("live process with stale Telegram receive must not appear healthy: %#v", health)
	}

	worker["state"] = "waiting"
	worker["last_poll_success_at"] = nil
	worker["receive_status"] = "unhealthy"
	worker["receive_error"] = "Telegram 已暂停接收。"
	health = a.botReceiveHealth(worker, now)
	if !boolean(health["process_running"]) || str(health["receive_status"]) != "unhealthy" ||
		str(health["receive_error"]) != "Telegram 已暂停接收。" {
		t.Fatalf("waiting worker must remain process-live but receive-unhealthy: %#v", health)
	}
}

func TestBotReceiveHealthWebhookEvidenceAndRestart(t *testing.T) {
	a := &App{}
	now := time.Now().Truncate(time.Second)
	worker := decode(encode(Row{
		"state":              "running",
		"heartbeat":          now.Unix(),
		"mode":               "webhook",
		"credential_version": "v1",
		"checked_at":         now.Add(-time.Minute).In(location).Format("2006-01-02 15:04:05"),
		"webhook_verified":   true,
		// An old remote error predating this worker start is historical context,
		// not proof that the current webhook is failing.
		"webhook_last_error_date": now.Add(-10 * time.Minute).Unix(),
	}))
	health := a.botReceiveHealth(worker, now)
	if !boolean(health["process_running"]) || !boolean(health["webhook_verified"]) ||
		boolean(health["receive_verified"]) || str(health["receive_status"]) != "webhook_ready" {
		t.Fatalf("restart without a local webhook sample must be ready-but-unverified: %#v", health)
	}

	a.botWebhookReceipts.record("v1", now.Add(-5*time.Second))
	health = a.botReceiveHealth(worker, now)
	if !boolean(health["receive_verified"]) || str(health["receive_status"]) != "webhook_healthy" ||
		integer(health["webhook_accepted_since_start"]) != 1 {
		t.Fatalf("successful callback should provide receive evidence: %#v", health)
	}

	worker["webhook_last_error_date"] = now.Unix()
	health = a.botReceiveHealth(worker, now)
	if str(health["receive_status"]) != "unhealthy" || boolean(health["receive_verified"]) {
		t.Fatalf("remote delivery error after last accepted callback must be unhealthy: %#v", health)
	}
}

func TestBotReceiveHealthWebhookErrorAfterWorkerStart(t *testing.T) {
	a := &App{}
	now := time.Now().Truncate(time.Second)
	worker := decode(encode(Row{
		"state":                   "running",
		"heartbeat":               now.Unix(),
		"mode":                    "webhook",
		"credential_version":      "v2",
		"checked_at":              now.Add(-time.Minute).In(location).Format("2006-01-02 15:04:05"),
		"webhook_verified":        true,
		"webhook_last_error_date": now.Add(-5 * time.Second).Unix(),
	}))
	health := a.botReceiveHealth(worker, now)
	if str(health["receive_status"]) != "unhealthy" || boolean(health["receive_verified"]) {
		t.Fatalf("current remote delivery error without a later callback must be unhealthy: %#v", health)
	}

	worker["state"] = "stopped"
	health = a.botReceiveHealth(worker, now)
	if boolean(health["process_running"]) || str(health["receive_status"]) != "worker_offline" {
		t.Fatalf("stopped worker must not be presented as running: %#v", health)
	}
}
