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
	for elapsed := time.Duration(0); elapsed <= botQueueStallLimit; elapsed += botQueueProbeInterval {
		at := start.Add(elapsed)
		a.recordBotQueueClaimError()
		a.recordBotQueueResult(nil, busy)
		counts := q.observe(at, true, nil)
		if counts.claimErrors != 1 || counts.finishErrors != 1 || q.healthy(at) != (elapsed < botQueueStallLimit) {
			t.Fatalf("uncommitted work at %s: %+v, healthy=%t", elapsed, counts, q.healthy(at))
		}
	}
	for elapsed := time.Duration(0); elapsed <= 2*botQueueStallLimit; elapsed += botQueueProbeInterval {
		at := start.Add(botQueueStallLimit + elapsed)
		a.recordBotQueueResult(nil, nil)
		a.recordBotQueueResult(busy, nil)
		counts := q.observe(at, true, nil)
		if !q.healthy(at) || counts.ok != 1 || counts.failed != 1 {
			t.Fatalf("ongoing progress marked unhealthy at %s: %+v", elapsed, counts)
		}
	}
}

func TestBotQueueHealthDetectsMissingAndFailedProbes(t *testing.T) {
	q := &botQueueHealth{}
	at := time.Now()
	q.observe(at, false, nil)
	if q.healthy(at.Add(4 * botQueueProbeInterval)) {
		t.Fatal("stale monitor remained healthy")
	}
	for i := 1; i <= 3; i++ {
		at = at.Add(botQueueProbeInterval)
		q.observe(at, false, context.DeadlineExceeded)
		if q.healthy(at) != (i < 3) {
			t.Fatalf("unexpected state after %d failed probes", i)
		}
	}
	q.observe(at, false, nil)
	if !q.healthy(at) {
		t.Fatal("successful monitor check did not recover")
	}
	q.observe(time.Time{}, false, nil)
	if !q.healthy(at.Add(time.Hour)) {
		t.Fatal("worker shutdown left a stale alarm")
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
	s, err := a.probeBotQueue(t.Context(), botID)
	if err != nil || s.ready || s.pending != 1 || s.expired != 0 || s.oldestSeconds < 120 {
		t.Fatalf("blocked tail: %+v err=%v", s, err)
	}
	if _, err := a.DB.Exec(`UPDATE ts_bot_update_queue SET lease_until=? WHERE bot_id=? AND update_id=3`, before, botID); err != nil {
		t.Fatal(err)
	}
	s, err = a.probeBotQueue(t.Context(), botID)
	if err != nil || !s.ready || s.pending != 1 || s.expired != 1 {
		t.Fatalf("expired lease: %+v err=%v", s, err)
	}
	a.Mux = http.NewServeMux()
	a.Register()
	a.botQueueHealth.observe(at.Add(-botQueueStallLimit), true, nil)
	for _, tc := range []struct {
		ready bool
		want  int
	}{{true, 503}, {false, 200}} {
		a.botQueueHealth.observe(at, tc.ready, nil)
		res := httptest.NewRecorder()
		a.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if res.Code != tc.want {
			t.Fatalf("health returned %d, want %d", res.Code, tc.want)
		}
	}
}
