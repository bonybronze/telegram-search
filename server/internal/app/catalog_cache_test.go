package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsSearchTimeoutErrorRecognizesDriverNetworkTimeout(t *testing.T) {
	err := &net.DNSError{Name: "mysql", Err: "i/o timeout", IsTimeout: true}
	if !isSearchTimeoutError(err) {
		t.Fatal("network read timeout should be treated as a transient search timeout")
	}
}

func TestCatalogCacheSharedFillMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	peer := &App{DB: app.DB, Root: app.Root}
	app.DB.SetMaxOpenConns(12)
	var loads atomic.Int32
	load := func(ctx context.Context, conn *sql.Conn) (any, error) {
		loads.Add(1)
		var database string
		if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
			return nil, err
		}
		return Row{"database": database}, nil
	}
	start := make(chan struct{})
	results := make(chan error, 24)
	var workers sync.WaitGroup
	for i := 0; i < cap(results); i++ {
		target := app
		if i%2 == 1 {
			target = peer
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			payload, err := target.catalogCachedJSON("shared-fill", load)
			if err == nil && !strings.Contains(str(decode(string(payload))["database"]), "starindex_install_test_") {
				err = fmt.Errorf("unexpected cached database")
			}
			results <- err
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if count := loads.Load(); count != 1 {
		t.Fatalf("two application caches performed %d loads for a shared cold key, want 1", count)
	}
	restarted := &App{DB: app.DB, Root: app.Root}
	if _, err := restarted.catalogCachedJSON("shared-fill", load); err != nil {
		t.Fatal(err)
	}
	if count := loads.Load(); count != 1 {
		t.Fatalf("restarted application did not reuse shared cache: %d loads", count)
	}
}

func TestCatalogCacheTimeoutUsesRecentGeneration(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	const key = "stale-timeout-fallback"
	state := app.catalogCacheState()
	version, err := app.catalogVersion(context.Background())
	if err != nil || version == 0 {
		t.Fatalf("catalog version = %d, err=%v", version, err)
	}
	memoryKey := hash("catalog-v1:"+key) + ":" + str(version)
	payload := []byte(`{"candidates":[{"id":42}],"total":1}`)
	state.mu.Lock()
	state.remember(memoryKey, payload, time.Now().Add(-time.Second))
	state.mu.Unlock()

	got, err := app.catalogCachedJSON(key, func(ctx context.Context, conn *sql.Conn) (any, error) {
		return nil, context.DeadlineExceeded
	})
	if err != nil {
		t.Fatalf("timeout fallback error = %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("timeout fallback payload = %s, want %s", got, payload)
	}
	if hits := app.catalogCacheMetrics()["stale_hits"]; integer(hits) != 1 {
		t.Fatalf("stale hit count = %v, want 1", hits)
	}
}

func TestCatalogCacheRollbackAndCommitMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	peer := &App{DB: app.DB, Root: app.Root}
	id := seedCatalogKeywordResource(t, app, Row{"title": "缓存中的标题"}, true)
	var loads atomic.Int32
	load := func(ctx context.Context, conn *sql.Conn) (any, error) {
		loads.Add(1)
		var title string
		if err := conn.QueryRowContext(ctx, "SELECT title FROM ts_resources WHERE id=?", id).Scan(&title); err != nil {
			return nil, err
		}
		return Row{"title": title}, nil
	}
	read := func(target *App, want string) {
		t.Helper()
		payload, err := target.catalogCachedJSON("rollback-and-commit", load)
		if err != nil || str(decode(string(payload))["title"]) != want {
			t.Fatalf("cached title = %s, error = %v, want %q", payload, err, want)
		}
	}
	read(app, "缓存中的标题")
	cancelled := errors.New("rollback this edit")
	if _, err := app.catalogTransaction(func(tx *sql.Tx) (Row, error) {
		if err := catalogUpdate(tx, "resources", id, Row{"title": "回滚的标题"}); err != nil {
			return nil, err
		}
		return nil, cancelled
	}); !errors.Is(err, cancelled) {
		t.Fatalf("rollback error = %v", err)
	}
	read(peer, "缓存中的标题")
	if count := loads.Load(); count != 1 {
		t.Fatalf("rollback unnecessarily invalidated shared cache: %d loads", count)
	}
	if _, err := app.catalogSaveResource(Row{"title": "提交后的标题"}, id, 0); err != nil {
		t.Fatal(err)
	}
	read(peer, "提交后的标题")
	read(app, "提交后的标题")
	if count := loads.Load(); count != 2 {
		t.Fatalf("committed edit did not load exactly one new generation: %d loads", count)
	}
}

func TestCatalogCacheFreshSearchInvalidationMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	peer := &App{DB: app.DB, Root: app.Root}
	const keyword = "缓存搜索样本"
	first := seedCatalogKeywordResource(t, app, Row{"title": keyword}, true)
	query := Row{"q": keyword}
	assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, app, query), first)
	assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, peer, query), first)

	if _, err := app.catalogSaveResource(Row{"title": keyword + "更新"}, first, 0); err != nil {
		t.Fatal(err)
	}
	result := searchCatalogKeywords(t, peer, query)
	if items := rowsOf(result["items"]); len(items) != 1 || str(items[0]["title"]) != keyword+"更新" {
		t.Fatalf("committed title is absent from a fresh search: %#v", result)
	}
	second := seedCatalogKeywordResource(t, app, Row{"title": keyword}, true)
	result = searchCatalogKeywords(t, peer, query)
	if integer(result["total"]) != 2 || len(rowsOf(result["items"])) != 2 {
		t.Fatalf("new resource is absent from cached candidates: %#v", result)
	}
	if _, err := app.catalogSaveResource(Row{"status": "hidden"}, first, 0); err != nil {
		t.Fatal(err)
	}
	result = searchCatalogKeywords(t, peer, query)
	assertCatalogKeywordResultIDs(t, result, second)
	if integer(result["total"]) != 1 {
		t.Fatalf("hidden resource remains in fresh search total: %#v", result)
	}
	if _, err := app.catalogDelete("resources", second, 0); err != nil {
		t.Fatal(err)
	}
	result = searchCatalogKeywords(t, peer, query)
	if integer(result["total"]) != 0 || len(rowsOf(result["items"])) != 0 {
		t.Fatalf("deleted resource remains in fresh search: %#v", result)
	}
	// A previously cached miss must disappear immediately when new matching
	// content commits; it must not wait for the negative-cache TTL.
	third := seedCatalogKeywordResource(t, app, Row{"title": keyword}, true)
	assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, peer, query), third)
}

func TestCatalogCacheInFlightOldGenerationMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	peer := &App{DB: app.DB, Root: app.Root}
	app.DB.SetMaxOpenConns(8)
	id := seedCatalogKeywordResource(t, app, Row{"title": "填充前"}, true)
	captured := make(chan struct{})
	resume := make(chan struct{})
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(resume) }) })
	var loads atomic.Int32
	load := func(ctx context.Context, conn *sql.Conn) (any, error) {
		call := loads.Add(1)
		var title string
		if err := conn.QueryRowContext(ctx, "SELECT title FROM ts_resources WHERE id=?", id).Scan(&title); err != nil {
			return nil, err
		}
		if call == 1 {
			close(captured)
			select {
			case <-resume:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return Row{"title": title}, nil
	}
	type outcome struct {
		payload []byte
		err     error
	}
	first := make(chan outcome, 1)
	go func() {
		payload, err := app.catalogCachedJSON("in-flight-edit", load)
		first <- outcome{payload, err}
	}()
	select {
	case <-captured:
	case <-time.After(5 * time.Second):
		t.Fatal("initial cache fill did not read its resource")
	}
	if _, err := peer.catalogSaveResource(Row{"title": "填充后"}, id, 0); err != nil {
		t.Fatal(err)
	}
	payload, err := peer.catalogCachedJSON("in-flight-edit", load)
	if err != nil || str(decode(string(payload))["title"]) != "填充后" {
		t.Fatalf("new generation was blocked by or reused old fill: %s, %v", payload, err)
	}
	release.Do(func() { close(resume) })
	select {
	case old := <-first:
		if old.err != nil || str(decode(string(old.payload))["title"]) != "填充前" {
			t.Fatalf("old in-flight request = %s, %v", old.payload, old.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old cache fill did not finish")
	}
	payload, err = app.catalogCachedJSON("in-flight-edit", load)
	if err != nil || str(decode(string(payload))["title"]) != "填充后" {
		t.Fatalf("late old fill poisoned subsequent request: %s, %v", payload, err)
	}
	if count := loads.Load(); count != 2 {
		t.Fatalf("generation race performed %d loads, want 2", count)
	}
}

func TestCatalogCacheSingleConnectionPoolMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	app.DB.SetMaxOpenConns(1)
	app.DB.SetMaxIdleConns(1)
	peer := &App{DB: app.DB, Root: app.Root}
	id := seedCatalogKeywordResource(t, app, Row{"title": "单连接搜索"}, true)
	query := Row{"q": "单连接搜索"}
	for _, target := range []*App{app, peer, app} {
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, target, query), id)
	}
	if _, err := peer.catalogSaveResource(Row{"title": "单连接搜索更新"}, id, 0); err != nil {
		t.Fatal(err)
	}
	assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, app, query), id)
}
