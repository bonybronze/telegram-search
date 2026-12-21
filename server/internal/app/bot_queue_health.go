package app

import (
	"context"
	"log"
	"sync"
	"time"
)

const (
	botQueueProbeInterval = 15 * time.Second
	botQueueStallLimit    = 2 * time.Minute
)

type botQueueCounters struct {
	ok, failed, claimErrors, finishErrors int64
}

// Only the process running this bot's consumers monitors their progress.
// HTTP probes read a snapshot; they never trigger additional queue queries.
type botQueueHealth struct {
	mu               sync.Mutex
	checked, waiting time.Time
	misses           int
	counts           botQueueCounters
}

func (a *App) recordBotQueueResult(processErr, finishErr error) {
	q := &a.botQueueHealth
	q.mu.Lock()
	defer q.mu.Unlock()
	if finishErr != nil {
		q.counts.finishErrors++
		return
	}
	// A durably scheduled retry also counts as progress. Clear the stall
	// immediately, without waiting for the next probe.
	q.waiting = time.Time{}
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

func (q *botQueueHealth) healthy(at time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.checked.IsZero() || (at.Sub(q.checked) < 4*botQueueProbeInterval &&
		q.misses < 3 && (q.waiting.IsZero() || at.Sub(q.waiting) < botQueueStallLimit))
}

func (q *botQueueHealth) observe(at time.Time, ready bool, err error) botQueueCounters {
	q.mu.Lock()
	defer q.mu.Unlock()
	counts := q.counts
	q.counts = botQueueCounters{}
	q.checked = at
	if err != nil {
		q.misses++
	} else {
		q.misses = 0
	}
	if err == nil && !ready {
		q.waiting = time.Time{}
	} else if err == nil && q.waiting.IsZero() && counts.ok+counts.failed == 0 {
		q.waiting = at
	}
	return counts
}

type botQueueSample struct {
	pending, expired, oldestSeconds int64
	ready                           bool
}

func (a *App) probeBotQueue(ctx context.Context, botID int64) (botQueueSample, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	at := time.Now().UnixMilli()
	var s botQueueSample
	var oldest int64
	// Both branches are bounded covering range reads. Never scan completed jobs,
	// fetch payloads or count a huge backlog just to decide whether to alert.
	err := a.DB.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(expired),0),COALESCE(MIN(due),?)
		FROM (
			(SELECT not_before AS due,0 AS expired FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_pending)
			 WHERE bot_id=? AND state='pending' AND not_before<=? ORDER BY not_before LIMIT 10000)
			UNION ALL
			(SELECT lease_until,1 FROM ts_bot_update_queue FORCE INDEX (idx_bot_update_lease)
			 WHERE bot_id=? AND state='running' AND lease_until<=? ORDER BY lease_until LIMIT 10000)
		) jobs`, at, botID, at, botID, at).Scan(&s.pending, &s.expired, &oldest)
	if err != nil {
		return s, err
	}
	s.pending -= s.expired
	s.oldestSeconds = (at - oldest) / 1000
	s.ready = s.expired > 0
	if !s.ready && s.pending > 0 {
		// A due tail behind a rate-limited head or a live lease isn't runnable.
		chats, err := a.botUpdateCandidates(ctx, botID, false)
		if err != nil {
			return s, err
		}
		s.ready = len(chats) > 0
	}
	return s, nil
}

func (a *App) runBotQueueMonitor(ctx context.Context, botID int64) {
	q := &a.botQueueHealth
	q.observe(time.Now(), false, nil)
	defer q.observe(time.Time{}, false, nil)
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
		c := q.observe(at, s.ready, err)
		healthy := q.healthy(at)
		warn := !healthy || err != nil || s.expired > 0 || s.pending >= 500 || s.oldestSeconds >= 60 ||
			c.failed+c.claimErrors+c.finishErrors > 0
		if healthy != wasHealthy || (warn && at.Sub(lastLog) >= time.Minute) {
			log.Printf("Bot queue monitor: healthy=%t probe_error=%T pending_cap10000=%d expired_cap10000=%d oldest_due_s=%d ready=%t last_15s_ok=%d failed=%d claim_errors=%d finish_errors=%d",
				healthy, err, s.pending, s.expired, s.oldestSeconds, s.ready, c.ok, c.failed, c.claimErrors, c.finishErrors)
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
