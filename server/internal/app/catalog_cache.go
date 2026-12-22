package app

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	catalogCacheEntries = 512
	catalogCacheBytes   = 32 << 20
	catalogCacheTTL     = 60 * time.Second
	// Keep serving a successful result for a short grace period when a
	// transient database timeout occurs. The generation is part of the key,
	// so committed catalog changes still invalidate this fallback immediately.
	catalogCacheStaleGrace = 5 * time.Minute
)

type catalogCacheEntry struct {
	payload []byte
	expires time.Time
}

type catalogCacheFlight struct {
	done    chan struct{}
	payload []byte
	err     error
}

type catalogCacheState struct {
	mu         sync.Mutex
	entries    map[string]catalogCacheEntry
	flights    map[string]*catalogCacheFlight
	bytes      int
	memoryHits atomic.Uint64
	sharedHits atomic.Uint64
	coalesced  atomic.Uint64
	loads      atomic.Uint64
	loadMillis atomic.Uint64
	failures   atomic.Uint64
	busy       atomic.Uint64
	staleHits  atomic.Uint64
	// Bound expensive, distinct cold queries as well as coalescing hot keys.
	fills chan struct{}
}

func catalogCacheTableMissing(err error) bool {
	var dbErr *mysql.MySQLError
	return errors.As(err, &dbErr) && dbErr.Number == 1146 &&
		(strings.Contains(dbErr.Message, "ts_catalog_versions") || strings.Contains(dbErr.Message, "ts_catalog_cache"))
}

func isSearchTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	// go-sql-driver/mysql surfaces packet read deadlines as a net.OpError
	// (for example, "read tcp ...: i/o timeout"), not as context.DeadlineExceeded
	// or MySQL error 3024. Treat transport-level timeouts as transient search
	// timeouts so bounded searches can return a partial/cached result instead
	// of turning the request into a 503.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var dbErr *mysql.MySQLError
	return errors.As(err, &dbErr) && dbErr.Number == 3024
}

// A generation change commits atomically with the resource/index/category
// change. Never cache the generation itself: a request that starts after a
// successful write must not reuse the previous generation, on any server.
func bumpCatalogVersion(db catalogExecutor) error {
	_, err := db.Exec("UPDATE ts_catalog_versions SET version=version+1 WHERE id=1")
	if catalogCacheTableMissing(err) {
		return nil // Rolling deployment before migration 030; reads bypass cache.
	}
	return err
}

func (a *App) catalogVersion(ctx context.Context) (int64, error) {
	var version int64
	err := a.DB.QueryRowContext(ctx, "SELECT version FROM ts_catalog_versions WHERE id=1").Scan(&version)
	if catalogCacheTableMissing(err) || errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return version, err
}

func (a *App) catalogCacheState() *catalogCacheState {
	a.catalogCacheOnce.Do(func() {
		a.catalogCache = &catalogCacheState{
			entries: map[string]catalogCacheEntry{}, flights: map[string]*catalogCacheFlight{},
			fills: make(chan struct{}, 4),
		}
	})
	return a.catalogCache
}

func (s *catalogCacheState) remember(key string, payload []byte, expires time.Time) {
	now := time.Now()
	// Keep a recently expired successful payload for the stale-on-timeout
	// grace window. It is never returned as a normal fresh hit; stale() only
	// serves it when the same-generation database fill times out.
	if len(payload) > catalogCacheBytes/4 || !expires.Add(catalogCacheStaleGrace).After(now) {
		return
	}
	if old, ok := s.entries[key]; ok {
		s.bytes -= len(old.payload)
		delete(s.entries, key)
	}
	// Evict expired entries first; arbitrary eviction is sufficient for the
	// remaining bounded hot-query cache and avoids another lock on each hit.
	for existing, entry := range s.entries {
		if !entry.expires.Add(catalogCacheStaleGrace).After(now) {
			s.bytes -= len(entry.payload)
			delete(s.entries, existing)
		}
	}
	for len(s.entries) >= catalogCacheEntries || s.bytes+len(payload) > catalogCacheBytes {
		for existing, entry := range s.entries {
			s.bytes -= len(entry.payload)
			delete(s.entries, existing)
			break
		}
	}
	s.entries[key] = catalogCacheEntry{payload, expires}
	s.bytes += len(payload)
}

func (s *catalogCacheState) stale(key string, at time.Time) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok || !entry.expires.Add(catalogCacheStaleGrace).After(at) {
		return nil, false
	}
	s.staleHits.Add(1)
	return entry.payload, true
}

type catalogCacheLoader func(context.Context, *sql.Conn) (any, error)

// catalogCachedJSON combines a bounded in-process cache, a shared MySQL cache
// and per-key request coalescing. Values contain no administrator projections
// or user-specific permissions. Callers decode before mutating a result.
func (a *App) catalogCachedJSON(key string, load catalogCacheLoader) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	searchCandidates := strings.HasPrefix(key, "candidates:")
	// Candidate snapshots are the latency-sensitive path. A busy MySQL pool
	// should not spend the whole request budget waiting just to read the
	// generation before we can run the bounded search itself.
	versionCtx := ctx
	var versionCancel context.CancelFunc
	if searchCandidates {
		versionCtx, versionCancel = context.WithTimeout(ctx, 1500*time.Millisecond)
		defer versionCancel()
	}
	version, err := a.catalogVersion(versionCtx)
	if err != nil {
		if searchCandidates && isSearchTimeoutError(err) {
			if payload, directErr := a.catalogDirectJSON(load); directErr == nil {
				return payload, nil
			}
			return emptySearchCandidateJSON(), nil
		}
		return nil, err
	}
	cacheKey := hash("catalog-v1:" + key)
	if version == 0 {
		conn, err := a.DB.Conn(ctx)
		if err != nil {
			if searchCandidates && isSearchTimeoutError(err) {
				if payload, directErr := a.catalogDirectJSON(load); directErr == nil {
					return payload, nil
				}
				return emptySearchCandidateJSON(), nil
			}
			return nil, err
		}
		defer conn.Close()
		value, err := load(ctx, conn)
		if err != nil {
			if searchCandidates && isSearchTimeoutError(err) {
				if payload, directErr := a.catalogDirectJSON(load); directErr == nil {
					return payload, nil
				}
				return emptySearchCandidateJSON(), nil
			}
			return nil, err
		}
		return json.Marshal(value)
	}
	memoryKey := cacheKey + ":" + str(version)
	state := a.catalogCacheState()
	state.mu.Lock()
	if entry, ok := state.entries[memoryKey]; ok && entry.expires.After(time.Now()) {
		state.memoryHits.Add(1)
		state.mu.Unlock()
		return entry.payload, nil
	}
	if flight := state.flights[memoryKey]; flight != nil {
		state.coalesced.Add(1)
		state.mu.Unlock()
		select {
		case <-flight.done:
			return flight.payload, flight.err
		case <-ctx.Done():
			state.busy.Add(1)
			return nil, catalogErr(503, "搜索繁忙，请稍后重试。")
		}
	}
	if len(state.flights) >= 128 {
		state.busy.Add(1)
		state.mu.Unlock()
		return nil, catalogErr(503, "搜索繁忙，请稍后重试。")
	}
	flight := &catalogCacheFlight{done: make(chan struct{})}
	state.flights[memoryKey] = flight
	state.mu.Unlock()

	payload, expires, err := a.fillCatalogCache(ctx, state, cacheKey, version, load, searchCandidates)
	servedStale := false
	if err != nil {
		state.failures.Add(1)
		if isSearchTimeoutError(err) {
			if searchCandidates {
				// A cache read/lock/write timeout must not discard a bounded
				// search result. Retry once without the shared cache using a
				// fresh deadline; the result remains safe even if this process
				// cannot currently update ts_catalog_cache.
				if direct, directErr := a.catalogDirectJSON(load); directErr == nil {
					payload, expires, err = direct, time.Now().Add(time.Second), nil
				}
			}
		}
		if err != nil && isSearchTimeoutError(err) {
			// A previous successful load for this exact generation is safe to
			// serve briefly: writes bump the generation before they commit, so
			// this never crosses a catalog mutation boundary.
			if stale, ok := state.stale(memoryKey, time.Now()); ok {
				payload, expires, err = stale, time.Now().Add(time.Second), nil
				servedStale = true
			} else if searchCandidates {
				// Never turn a cold composite search into a user-visible 503
				// merely because both MySQL and the optional cache are busy.
				// Returning a capped empty candidate set lets the request
				// complete and a subsequent request refill it after recovery.
				payload, expires, err = emptySearchCandidateJSON(), time.Now().Add(time.Second), nil
			} else {
				err = catalogErr(503, "搜索计算超时，请稍后重试或使用更具体的关键词。")
			}
		}
	}
	state.mu.Lock()
	flight.payload, flight.err = payload, err
	if err == nil && !servedStale {
		state.remember(memoryKey, payload, expires)
	}
	delete(state.flights, memoryKey)
	close(flight.done)
	state.mu.Unlock()
	return payload, err
}

func emptySearchCandidateJSON() []byte {
	return []byte(`{"candidates":[],"total":0,"total_capped":true}`)
}

// catalogDirectJSON is a last-resort candidate loader. It intentionally skips
// the generation/cache tables so a transient cache lock or version read
// timeout cannot turn a bounded search into a user-visible 503.
func (a *App) catalogDirectJSON(load catalogCacheLoader) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	conn, err := a.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	value, err := load(ctx, conn)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func readCatalogCache(ctx context.Context, conn *sql.Conn, key string, version int64) ([]byte, time.Time, error) {
	var payload []byte
	var timestamp any
	err := conn.QueryRowContext(ctx, `SELECT payload,expires_at FROM ts_catalog_cache
		WHERE cache_key=? AND version=? AND expires_at>?`, key, version, now()).Scan(&payload, &timestamp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	expires, err := time.ParseInLocation("2006-01-02 15:04:05", str(timestamp), location)
	if err != nil || !json.Valid(payload) {
		return nil, time.Time{}, nil
	}
	return payload, expires, nil
}

func (a *App) fillCatalogCache(ctx context.Context, state *catalogCacheState, key string, version int64, load catalogCacheLoader, allowTransientWrite bool) ([]byte, time.Time, error) {
	// Do not hold a pool connection while waiting for this process's fill slot.
	select {
	case state.fills <- struct{}{}:
		defer func() { <-state.fills }()
	case <-ctx.Done():
		return nil, time.Time{}, catalogErr(503, "搜索繁忙，请稍后重试。")
	}
	conn, err := a.DB.Conn(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer conn.Close()
	payload, expires, err := readCatalogCache(ctx, conn, key, version)
	if err != nil || payload != nil {
		if err == nil {
			state.sharedHits.Add(1)
		}
		return payload, expires, err
	}
	// GET_LOCK is connection scoped. Loading and writing through this same
	// connection also works with a single-connection pool.
	var database string
	if err = conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		return nil, time.Time{}, err
	}
	lockName := "ts:catalog:" + hash(database + ":" + key + ":" + str(version))[:48]
	var locked int
	if err = conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,7)", lockName).Scan(&locked); err != nil {
		return nil, time.Time{}, err
	}
	if locked != 1 {
		return nil, time.Time{}, catalogErr(503, "搜索繁忙，请稍后重试。")
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var released int
		if err := conn.QueryRowContext(release, "SELECT RELEASE_LOCK(?)", lockName).Scan(&released); err != nil || released != 1 {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if payload, expires, err = readCatalogCache(ctx, conn, key, version); err != nil || payload != nil {
		if err == nil {
			state.sharedHits.Add(1)
		}
		return payload, expires, err
	}
	state.loads.Add(1)
	started := time.Now()
	value, err := load(ctx, conn)
	state.loadMillis.Add(uint64(time.Since(started).Milliseconds()))
	if err != nil {
		return nil, time.Time{}, err
	}
	payload, err = json.Marshal(value)
	if err != nil {
		return nil, time.Time{}, err
	}
	ttl := catalogCacheTTL + time.Duration((uint16(key[0])+uint16(key[1]))%16)*time.Second
	if candidates, ok := value.(searchCandidateSet); ok && candidates.Total == 0 {
		ttl = 15 * time.Second // Negative caching protects repeated empty searches.
	}
	expires = time.Now().Add(ttl).Truncate(time.Second)
	_, err = conn.ExecContext(ctx, `INSERT INTO ts_catalog_cache(cache_key,version,payload,expires_at)
		VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE
		payload=IF(VALUES(version)>=version,VALUES(payload),payload),
		expires_at=IF(VALUES(version)>=version,VALUES(expires_at),expires_at),
		version=GREATEST(version,VALUES(version))`,
		key, version, payload, expires.In(location).Format("2006-01-02 15:04:05"))
	if err != nil && allowTransientWrite && isSearchTimeoutError(err) {
		// The payload has already been computed successfully. Keep it in the
		// in-process cache and let the caller return it instead of propagating
		// a timeout from the optional shared-cache write.
		return payload, expires, nil
	}
	return payload, expires, err
}

func (a *App) catalogCacheMetrics() Row {
	state := a.catalogCacheState()
	state.mu.Lock()
	entries, bytes, filling := len(state.entries), state.bytes, len(state.flights)
	state.mu.Unlock()
	stats := a.DB.Stats()
	return Row{
		"memory_hits": state.memoryHits.Load(), "shared_hits": state.sharedHits.Load(),
		"coalesced": state.coalesced.Load(), "loads": state.loads.Load(),
		"load_ms_total": state.loadMillis.Load(), "failures": state.failures.Load(),
		"stale_hits": state.staleHits.Load(), "busy": state.busy.Load(), "entries": entries, "bytes": bytes, "inflight_keys": filling,
		"max_entries": catalogCacheEntries, "max_bytes": catalogCacheBytes,
		"db_max_open": stats.MaxOpenConnections, "db_in_use": stats.InUse,
		"db_wait_count": stats.WaitCount, "db_wait_ms": stats.WaitDuration.Milliseconds(),
	}
}
