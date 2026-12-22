package app

import (
	"context"
	"database/sql"
	"log"
	"sync"
	"time"
)

const (
	botQueueProbeInterval     = 15 * time.Second
	botQueueMonitorStaleLimit = 60 * time.Second
	botQueueWarnAge           = 30 * time.Second
	botQueueCriticalAge       = 2 * time.Minute
	botQueueSampleLimit       = 10_000
)

type botQueueCounters struct {
	ok, failed, claimErrors, finishErrors int64
}

// Only the process running this bot's consumers monitors their progress.
// HTTP probes read a snapshot; they never trigger additional queue queries.
type botQueueHealth struct {
	mu         sync.Mutex
	checked    time.Time
	misses     int
	counts     botQueueCounters
	sample     botQueueSample
	probeError bool
}

func (a *App) recordBotQueueResult(processErr, finishErr error) {
	q := &a.botQueueHealth
	q.mu.Lock()
	defer q.mu.Unlock()
	if finishErr != nil {
		q.counts.finishErrors++
		return
	}
	// Result counters describe worker activity; congestion is derived from
	// enqueue age, so even continuous successful work cannot hide queue delay.
	if processErr != nil {
		q.counts.failed++
	} else {
		q.counts.ok++
	}
}

func (a *App) recordBotQueueClaimError() {
	q := &a.botQueueHealth
	q.mu.Lock()
	q.counts.claimErrors++
	q.mu.Unlock()
}

// healthy is deliberately only a liveness check. Queue congestion must not
// make aaPanel restart an otherwise live process and discard useful work.
func (q *botQueueHealth) healthy(at time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.checked.IsZero() || at.Sub(q.checked) < botQueueMonitorStaleLimit
}

func (q *botQueueHealth) observe(at time.Time, sample botQueueSample, err error) botQueueCounters {
	q.mu.Lock()
	defer q.mu.Unlock()
	counts := q.counts
	q.counts = botQueueCounters{}
	q.checked = at
	q.sample = sample
	q.probeError = err != nil
	if err != nil {
		q.misses++
	} else {
		q.misses = 0
	}
	return counts
}

type botQueueSample struct {
	pendingDueCapped, expiredLeaseCapped      int64
	oldestDueSeconds, oldestPendingAgeSeconds int64
	hasOldestPending, hasRunnableHead         bool
}

func (a *App) probeBotQueue(ctx context.Context, botID int64) (botQueueSample, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	at := time.Now().UnixMilli()
	var s botQueueSample
	var oldestDue int64
	// Both branches are bounded covering range reads. Never scan completed jobs,
	// fetch payloads or count a huge backlog just to decide whether to alert.
	err := a.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(expired=0),0),COALESCE(SUM(expired=1),0),COALESCE(MIN(due),?)
		FROM (
			(SELECT not_before AS due,0 AS expired FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending)
			 WHERE bot_id=? AND state='pending' AND not_before<=? ORDER BY not_before LIMIT ?)
			UNION ALL
			(SELECT lease_until,1 FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_lease)
			 WHERE bot_id=? AND state='running' AND lease_until<=? ORDER BY lease_until LIMIT ?)
		) jobs`, at, botID, at, botQueueSampleLimit, botID, at, botQueueSampleLimit).
		Scan(&s.pendingDueCapped, &s.expiredLeaseCapped, &oldestDue)
	if err != nil {
		return s, err
	}
	s.oldestDueSeconds = max(int64(0), (at-oldestDue)/1000)

	// This one-row covering-index lookup includes delayed pending heads as well
	// as due rows. created_at is the actual enqueue age; not_before is only the
	// retry schedule and is not a valid measure of user-visible wait.
	var createdAt time.Time
	err = a.DB.QueryRowContext(ctx, `SELECT created_at FROM ts_bot_update_queue
		FORCE INDEX (idx_bot_update_pending_age)
		WHERE bot_id=? AND state='pending' ORDER BY created_at ASC LIMIT 1`, botID).Scan(&createdAt)
	if err == nil {
		s.hasOldestPending = true
		s.oldestPendingAgeSeconds = max(int64(0), int64(time.Since(createdAt).Seconds()))
	} else if err != sql.ErrNoRows {
		return s, err
	}

	s.hasRunnableHead = s.expiredLeaseCapped > 0
	if !s.hasRunnableHead && s.pendingDueCapped > 0 {
		chats, err := a.botUpdateCandidates(ctx, botID, false)
		if err != nil {
			return s, err
		}
		s.hasRunnableHead = len(chats) > 0
	}
	return s, nil
}

// botQueueCongestionStatus exposes an independent queue-SLO snapshot for an
// authenticated admin API without changing the process liveness contract.
func (a *App) botQueueCongestionStatus() Row {
	return a.botQueueHealth.congestionStatus()
}

func (q *botQueueHealth) congestionStatus() Row {
	q.mu.Lock()
	defer q.mu.Unlock()
	state, reason := "healthy", "no_slow_pending"
	if q.probeError {
		state, reason = "unknown", "probe_failed"
	} else if q.sample.hasOldestPending && q.sample.oldestPendingAgeSeconds >= int64(botQueueCriticalAge.Seconds()) {
		state, reason = "critical", "oldest_pending_age"
	} else if q.sample.hasOldestPending && q.sample.oldestPendingAgeSeconds >= int64(botQueueWarnAge.Seconds()) {
		state, reason = "congested", "oldest_pending_age"
	}
	return Row{
		"state": state, "reason": reason,
		"checked_at":                  q.checked.In(location).Format("2006-01-02 15:04:05"),
		"oldest_pending_age_seconds":  q.sample.oldestPendingAgeSeconds,
		"has_oldest_pending":          q.sample.hasOldestPending,
		"pending_due_sample_capped":   q.sample.pendingDueCapped,
		"expired_lease_sample_capped": q.sample.expiredLeaseCapped,
		"sample_limit":                botQueueSampleLimit,
		"has_runnable_head":           q.sample.hasRunnableHead,
		"probe_failures":              q.misses,
	}
}

func (a *App) runBotQueueMonitor(ctx context.Context, botID int64) {
	q := &a.botQueueHealth
	q.observe(time.Now(), botQueueSample{}, nil)
	defer q.observe(time.Time{}, botQueueSample{}, nil)
	ticker := time.NewTicker(botQueueProbeInterval)
	defer ticker.Stop()
	var lastLog time.Time
	wasHealthy := true
	for ctx.Err() == nil {
		s, err := a.probeBotQueue(ctx, botID)
		if ctx.Err() != nil {
			return
		}
		at := time.Now()
		c := q.observe(at, s, err)
		healthy := q.healthy(at)
		state := str(q.congestionStatus()["state"])
		warn := !healthy || err != nil || state != "healthy" ||
			s.pendingDueCapped >= 500 || s.expiredLeaseCapped > 0 ||
			c.failed+c.claimErrors+c.finishErrors > 0
		if healthy != wasHealthy || (warn && at.Sub(lastLog) >= time.Minute) {
			log.Printf("Bot queue monitor: liveness=%t congestion=%s probe_error=%T pending_due_sample_capped=%d expired_lease_sample_capped=%d sample_limit=%d oldest_due_s=%d oldest_pending_age_s=%d has_runnable_head=%t last_15s_ok=%d failed=%d claim_errors=%d finish_errors=%d",
				healthy, state, err, s.pendingDueCapped, s.expiredLeaseCapped, botQueueSampleLimit,
				s.oldestDueSeconds, s.oldestPendingAgeSeconds, s.hasRunnableHead, c.ok, c.failed, c.claimErrors, c.finishErrors)
			lastLog = at
		}
		wasHealthy = healthy
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
