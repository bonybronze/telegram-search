package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBotQueueHealthStallAndRecovery(t *testing.T) {
	a := &App{}
	q := &a.botQueueHealth
	start := time.Now()
	if !q.healthy(start) {
		t.Fatal("inactive queue broke web-only health check")
	}
	busy := errors.New("worker failed")
	for elapsed := time.Duration(0); elapsed <= botQueueCriticalAge; elapsed += botQueueProbeInterval {
		at := start.Add(elapsed)
		a.recordBotQueueClaimError()
		a.recordBotQueueResult(nil, busy)
		counts := q.observe(at, botQueueSample{hasOldestPending: true, oldestPendingAgeSeconds: 180}, nil)
		if counts.claimErrors != 1 || counts.finishErrors != 1 || !q.healthy(at) {
			t.Fatalf("uncommitted work at %s: %+v, healthy=%t", elapsed, counts, q.healthy(at))
		}
		if got := str(q.congestionStatus()["state"]); got != "critical" {
			t.Fatalf("ongoing queue congestion state=%q, want critical", got)
		}
	}
	for elapsed := time.Duration(0); elapsed <= 2*botQueueCriticalAge; elapsed += botQueueProbeInterval {
		at := start.Add(botQueueCriticalAge + elapsed)
		a.recordBotQueueResult(nil, nil)
		a.recordBotQueueResult(busy, nil)
		counts := q.observe(at, botQueueSample{}, nil)
		if !q.healthy(at) || counts.ok != 1 || counts.failed != 1 {
			t.Fatalf("ongoing progress marked unhealthy at %s: %+v", elapsed, counts)
		}
		if got := str(q.congestionStatus()["state"]); got != "healthy" {
			t.Fatalf("recovered queue state=%q, want healthy", got)
		}
	}
}

func TestBotQueueHealthDetectsMissingAndFailedProbes(t *testing.T) {
	q := &botQueueHealth{}
	at := time.Now()
	q.observe(at, botQueueSample{}, nil)
	if q.healthy(at.Add(4 * botQueueProbeInterval)) {
		t.Fatal("stale monitor remained live")
	}
	for i := 1; i <= 3; i++ {
		at = at.Add(botQueueProbeInterval)
		q.observe(at, botQueueSample{}, context.DeadlineExceeded)
		if !q.healthy(at) {
			t.Fatalf("probe failures incorrectly changed liveness after %d checks", i)
		}
		if str(q.congestionStatus()["state"]) != "unknown" {
			t.Fatalf("probe failure %d was not represented as unknown queue status", i)
		}
	}
	q.observe(at, botQueueSample{}, nil)
	if !q.healthy(at) {
		t.Fatal("successful monitor check did not recover")
	}
	q.observe(time.Time{}, botQueueSample{}, nil)
	if !q.healthy(at.Add(time.Hour)) {
		t.Fatal("stopped monitor left an unhealthy liveness state")
	}
}

func TestBotQueueHealthProbeMySQL(t *testing.T) {
	a := newCatalogKeywordSearchFixture(t)
	const botID = int64(123)
	at := time.Now()
	after := at.Add(time.Hour).UnixMilli()
	before := at.Add(-2 * time.Minute).UnixMilli()
	delayed := queueFixtureRow(botID, 1, 10, "pending")
	delayed["not_before"] = after
	tail := queueFixtureRow(botID, 2, 10, "pending")
	tail["not_before"] = before
	running := queueFixtureRow(botID, 3, 20, "running")
	running["lease_until"] = after
	insertBotUpdateQueueRows(t, a, []Row{delayed, tail, running,
		queueFixtureRow(botID+1, 4, 10, "pending"), queueFixtureRow(botID, 5, 30, "done")})
	old := at.Add(-3 * time.Minute).In(location).Format("2006-01-02 15:04:05")
	if _, err := a.DB.Exec(`UPDATE ts_bot_update_queue SET created_at=? WHERE bot_id=? AND update_id=2`, old, botID); err != nil {
		t.Fatal(err)
	}
	s, err := a.probeBotQueue(t.Context(), botID)
	if err != nil || s.hasRunnableHead || s.pendingDueCapped != 1 || s.expiredLeaseCapped != 0 ||
		s.oldestDueSeconds < 120 || s.oldestPendingAgeSeconds < 180 {
		t.Fatalf("blocked tail: %+v err=%v", s, err)
	}
	a.botQueueHealth.observe(at, s, nil)
	status := a.botQueueCongestionStatus()
	if str(status["state"]) != "critical" || integer(status["oldest_pending_age_seconds"]) < 180 ||
		integer(status["pending_due_sample_capped"]) != 1 || integer(status["sample_limit"]) != botQueueSampleLimit {
		t.Fatalf("unexpected independent congestion status: %#v", status)
	}
	if !a.botQueueHealth.healthy(at) {
		t.Fatal("queue congestion must not affect liveness")
	}
	if _, err := a.DB.Exec(`UPDATE ts_bot_update_queue SET lease_until=? WHERE bot_id=? AND update_id=3`, before, botID); err != nil {
		t.Fatal(err)
	}
	s, err = a.probeBotQueue(t.Context(), botID)
	if err != nil || !s.hasRunnableHead || s.pendingDueCapped != 1 || s.expiredLeaseCapped != 1 {
		t.Fatalf("expired lease: %+v err=%v", s, err)
	}
	a.Mux = http.NewServeMux()
	a.Register()
	a.botQueueHealth.observe(at, botQueueSample{hasOldestPending: true, oldestPendingAgeSeconds: 180}, nil)
	for _, tc := range []struct {
		want int
	}{{200}} {
		res := httptest.NewRecorder()
		a.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if res.Code != tc.want {
			t.Fatalf("/healthz returned %d during queue congestion, want liveness %d", res.Code, tc.want)
		}
	}
}
