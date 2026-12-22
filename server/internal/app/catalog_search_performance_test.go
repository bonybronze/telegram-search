package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// This is deliberately opt-in: it builds a large, isolated database and never
// inserts synthetic resources into the configured application database.
func TestCatalogSearchScaleMySQL(t *testing.T) {
	if os.Getenv("STARINDEX_SEARCH_PERF") != "1" {
		t.Skip("set STARINDEX_SEARCH_PERF=1 and STARINDEX_INSTALL_TEST=1 for isolated scale measurements")
	}
	count := searchPerformanceEnvInt(t, "STARINDEX_SEARCH_PERF_ROWS", 1_000_000, 1_000, 2_000_000)
	concurrency := searchPerformanceEnvInt(t, "STARINDEX_SEARCH_PERF_CONCURRENCY", 32, 1, 128)
	requests := searchPerformanceEnvInt(t, "STARINDEX_SEARCH_PERF_REQUESTS", 128, 1, 4096)
	seedStarted := time.Now()
	a := newCatalogSearchScaleFixture(t, count)
	var mysqlVersion string
	if err := a.DB.QueryRow("SELECT VERSION()").Scan(&mysqlVersion); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture: resources=%d seed=%s MySQL=%s Go=%s cpu=%d request_concurrency=%d pool_max=%d", count, time.Since(seedStarted).Round(time.Millisecond), mysqlVersion, runtime.Version(), runtime.NumCPU(), concurrency, a.DB.Stats().MaxOpenConnections)
	storage, err := query(a.DB, `SELECT table_name,data_length,index_length
		FROM information_schema.tables WHERE table_schema=DATABASE()
		AND table_name IN ('ts_resources','ts_resource_search_terms') ORDER BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture storage bytes (InnoDB estimates): %s", encode(storage))

	for _, plan := range []struct {
		name, query string
		args        []any
	}{
		{"published_window", "SELECT id FROM ts_resources WHERE status='published' ORDER BY id DESC LIMIT 5000", nil},
		{"community_window", "SELECT id FROM ts_resources WHERE status='published' AND is_post=0 ORDER BY id DESC LIMIT 5000", nil},
		{"type_window", "SELECT id FROM ts_resources WHERE status='published' AND type='group' ORDER BY id DESC LIMIT 5000", nil},
		{"category_window", "SELECT id FROM ts_resources WHERE category_id=1 AND status='published' ORDER BY id DESC LIMIT 5000", nil},
		{"recent_window", "SELECT id FROM ts_resources WHERE status='published' AND created_at>=? ORDER BY created_at DESC,id DESC LIMIT 5000", []any{future(-7 * 24 * time.Hour)}},
		{"featured_window", "SELECT id FROM ts_resources WHERE status='published' AND featured=1 ORDER BY id DESC LIMIT 5000", nil},
		{"admin_default", "SELECT id FROM ts_resources ORDER BY featured DESC,id DESC LIMIT 12", nil},
		{"term_lookup", "SELECT r.id FROM ts_resource_search_terms t JOIN ts_resources r ON r.id=t.resource_id WHERE t.term=CAST(? AS BINARY) AND r.status='published' LIMIT 5000", []any{"~server"}},
	} {
		var raw string
		if err := a.DB.QueryRow("EXPLAIN FORMAT=JSON "+plan.query, plan.args...).Scan(&raw); err != nil {
			t.Fatalf("explain %s: %v", plan.name, err)
		}
		var decoded any
		if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
			t.Fatal(err)
		}
		compact, _ := json.Marshal(decoded)
		t.Logf("explain %s: %s", plan.name, compact)
	}
	for _, keyword := range []string{"中文资源", "服务器"} {
		statement, args, _ := searchCandidateStatement(keyword, "r.status='published'", nil, true)
		var raw string
		if err := a.DB.QueryRow("EXPLAIN FORMAT=JSON "+statement, args...).Scan(&raw); err != nil {
			t.Fatalf("explain actual candidate %q: %v", keyword, err)
		}
		var decoded any
		if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
			t.Fatal(err)
		}
		t.Logf("explain actual_candidate keyword=%q: %s", keyword, encode(searchPerformancePlanHints(decoded)))
	}

	var published int64
	if err := a.DB.QueryRow("SELECT COUNT(*) FROM ts_resources WHERE status='published'").Scan(&published); err != nil {
		t.Fatal(err)
	}
	scenarios := []struct {
		name, keyword string
		want          int64
	}{
		{"empty", "", published},
		{"hot", "中文资源", searchPerformanceExpectedCount(count, func(id int) bool { return id%10 != 0 })},
		{"concept", "服务器", searchPerformanceExpectedCount(count, func(id int) bool { return id%10 == 0 && id%1000 != 0 })},
		{"rare", "量子监听", searchPerformanceExpectedCount(count, func(id int) bool { return id%1000 == 0 })},
		{"miss", "不存在的陌生关键词", 0},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			input := Row{"q": scenario.keyword, "page_size": 12}
			started := time.Now()
			first, err := a.Search(input, "web")
			if err != nil {
				t.Fatal(err)
			}
			cold := time.Since(started)
			if total := integer(first["total"]); total != scenario.want {
				t.Fatalf("total=%d want=%d", total, scenario.want)
			}
			if count := len(rowsOf(first["items"])); count > 12 || (scenario.want > 0 && count == 0) {
				t.Fatalf("unexpected result count %d for total %d", count, scenario.want)
			}

			before := a.DB.Stats()
			durations, elapsed := searchPerformanceRequests(t, a, input, concurrency, requests)
			after := a.DB.Stats()
			t.Logf("search keyword=%q total=%d cold=%s warm_requests=%d concurrent=%d elapsed=%s throughput=%.1f/s warm_p50=%s warm_p95=%s warm_max=%s db_wait_count=%d db_wait_duration=%s",
				scenario.keyword, scenario.want, cold.Round(time.Microsecond), requests, concurrency, elapsed.Round(time.Millisecond), float64(requests)/elapsed.Seconds(),
				searchPerformancePercentile(durations, 50), searchPerformancePercentile(durations, 95), durations[len(durations)-1].Round(time.Microsecond),
				after.WaitCount-before.WaitCount, (after.WaitDuration - before.WaitDuration).Round(time.Millisecond))

			if integer(first["window_total"]) > 12 {
				pageInput := catalogMerge(input, Row{"page": 2, "search_token": first["search_token"]})
				page, err := a.Search(pageInput, "web")
				if err != nil {
					t.Fatal(err)
				}
				want := catalogKeywordResultIDs(page)
				repeated, pageElapsed := searchPerformanceRequests(t, a, pageInput, concurrency, requests)
				again, err := a.Search(pageInput, "web")
				if err != nil || encode(catalogKeywordResultIDs(again)) != encode(want) {
					t.Fatalf("stable snapshot paging changed: %v", err)
				}
				t.Logf("page keyword=%q requests=%d elapsed=%s throughput=%.1f/s p50=%s p95=%s",
					scenario.keyword, requests, pageElapsed.Round(time.Millisecond), float64(requests)/pageElapsed.Seconds(),
					searchPerformancePercentile(repeated, 50), searchPerformancePercentile(repeated, 95))
			}
		})
	}
	t.Run("concurrent_cold_key", func(t *testing.T) {
		// This combination has not been queried above. All workers arrive
		// before its first cache fill, unlike the pre-warmed measurements.
		input := Row{"q": "服务器", "type": "channel", "page_size": 12}
		durations, elapsed := searchPerformanceRequests(t, a, input, concurrency, requests)
		t.Logf("cold burst requests=%d concurrent=%d elapsed=%s p50=%s p95=%s max=%s",
			requests, concurrency, elapsed.Round(time.Millisecond),
			searchPerformancePercentile(durations, 50), searchPerformancePercentile(durations, 95), durations[len(durations)-1].Round(time.Microsecond))
	})
	t.Run("composite_broad_candidate_window", func(t *testing.T) {
		// Give the broad location concept a real posting list overlapping the
		// broad server concept. This exercises the same bounded-ID filter used
		// by a query such as "香港服务器" without touching the configured DB.
		if _, err := a.DB.Exec(`INSERT INTO ts_resource_search_terms(term,resource_id,weight)
			SELECT '~hong-kong',id,10 FROM ts_resources WHERE MOD(id,10)=0`); err != nil {
			t.Fatal(err)
		}
		input := Row{"q": "香港服务器", "page_size": 12}
		started := time.Now()
		first, err := a.Search(input, "web")
		cold := time.Since(started)
		if err != nil {
			t.Fatal(err)
		}
		if len(rowsOf(first["items"])) != 12 || integer(first["total"]) <= 12 ||
			integer(first["total"]) > searchWindowLimit || !boolean(first["has_more"]) {
			t.Fatalf("unexpected composite window: total=%v items=%d has_more=%v",
				first["total"], len(rowsOf(first["items"])), first["has_more"])
		}
		if cold >= 3*time.Second {
			t.Fatalf("composite cold search took %s; bounded lookup should finish before the request deadline", cold)
		}
		t.Logf("composite broad cold search duration=%s total=%v", cold.Round(time.Microsecond), first["total"])
	})
}

func searchPerformancePlanHints(value any) []Row {
	hints := []Row{}
	var visit func(any)
	visit = func(value any) {
		switch node := value.(type) {
		case []any:
			for _, child := range node {
				visit(child)
			}
		case map[string]any:
			if _, isTable := node["table_name"]; isTable {
				hint := Row{}
				for _, key := range []string{"table_name", "access_type", "key", "used_key_parts", "rows_examined_per_scan", "rows_produced_per_join", "using_index"} {
					if value, ok := node[key]; ok {
						hint[key] = value
					}
				}
				hints = append(hints, hint)
			}
			for _, key := range []string{"using_temporary_table", "using_filesort"} {
				if flag, ok := node[key].(bool); ok && flag {
					hints = append(hints, Row{key: true})
				}
			}
			keys := make([]string, 0, len(node))
			for key := range node {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				visit(node[key])
			}
		}
	}
	visit(value)
	return hints
}

func searchPerformanceEnvInt(t *testing.T, name string, def, low, high int) int {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		return def
	}
	number, err := strconv.Atoi(value)
	if err != nil || number < low || number > high {
		t.Fatalf("%s must be %d..%d", name, low, high)
	}
	return number
}

func searchPerformanceExpectedCount(count int, match func(int) bool) int64 {
	var total int64
	for id := 1; id <= count; id++ {
		if id%23 != 0 && match(id) {
			total++
		}
	}
	return total
}

func searchPerformancePercentile(sorted []time.Duration, percentile int) time.Duration {
	offset := (len(sorted)*percentile+99)/100 - 1
	return sorted[max(0, min(offset, len(sorted)-1))].Round(time.Microsecond)
}

func searchPerformanceRequests(t *testing.T, a *App, input Row, concurrency, requests int) ([]time.Duration, time.Duration) {
	t.Helper()
	jobs := make(chan int, requests)
	type result struct {
		duration time.Duration
		err      error
	}
	results := make(chan result, requests)
	for i := 0; i < requests; i++ {
		jobs <- i
	}
	close(jobs)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < min(concurrency, requests); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for range jobs {
				since := time.Now()
				_, err := a.Search(input, "web")
				results <- result{time.Since(since), err}
			}
		}()
	}
	started := time.Now()
	close(start)
	workers.Wait()
	elapsed := time.Since(started)
	close(results)
	durations := make([]time.Duration, 0, requests)
	var failures int
	var firstError error
	for result := range results {
		durations = append(durations, result.duration)
		if result.err != nil {
			failures++
			if firstError == nil {
				firstError = result.err
			}
		}
	}
	if failures != 0 {
		t.Fatalf("%d/%d requests failed: %v", failures, requests, firstError)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	return durations, elapsed
}

func newCatalogSearchScaleFixture(t *testing.T, count int) *App {
	t.Helper()
	a := newCatalogKeywordSearchFixture(t)
	a.DB.SetMaxOpenConns(32)
	a.DB.SetMaxIdleConns(32)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	for _, statement := range []string{
		"CREATE TABLE perf_digits (n INT UNSIGNED PRIMARY KEY)",
		"INSERT INTO perf_digits(n) VALUES (0),(1),(2),(3),(4),(5),(6),(7),(8),(9)",
		"CREATE TABLE perf_numbers (n INT UNSIGNED PRIMARY KEY)",
		"INSERT INTO perf_numbers(n) SELECT a.n+10*b.n+100*c.n+1000*d.n FROM perf_digits a CROSS JOIN perf_digits b CROSS JOIN perf_digits c CROSS JOIN perf_digits d",
		"CREATE TABLE perf_terms (title VARCHAR(180) NOT NULL,term VARBINARY(100) NOT NULL,weight TINYINT UNSIGNED NOT NULL,PRIMARY KEY(title,term))",
	} {
		if _, err := a.DB.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	for category := 1; category <= 8; category++ {
		if _, err := a.DB.ExecContext(ctx, "INSERT INTO ts_categories(id,name,created_at) VALUES(?,?,?)", category, fmt.Sprintf("性能分类%d", category), now()); err != nil {
			t.Fatal(err)
		}
	}
	// Generate the vocabulary with the production tokenizer. The fixture uses
	// repeated short titles so a million rows stay practical on a laptop; the
	// hot 90% match is intentionally harder than a selective real-world query.
	for _, title := range []string{"中文资源", "服务器", "量子监听"} {
		terms := catalogResourceSearchTerms(Row{"title": title})
		terms[""] = 0
		for term, weight := range terms {
			if _, err := a.DB.ExecContext(ctx, "INSERT INTO perf_terms(title,term,weight) VALUES(?,?,?)", title, []byte(term), weight); err != nil {
				t.Fatal(err)
			}
		}
	}
	for base := 0; base < count; base += 10_000 {
		last := min(base+10_000, count)
		_, err := a.DB.ExecContext(ctx, `INSERT INTO ts_resources
			(id,title,description,url,url_hash,type,category_id,status,members,tags,featured,source,created_at,updated_at)
			SELECT n,
				CASE WHEN MOD(n,1000)=0 THEN '量子监听' WHEN MOD(n,10)=0 THEN '服务器' ELSE '中文资源' END,
				'',CONCAT('https://t.me/scale_fixture_',n),SHA2(CONCAT('scale_fixture_',n),256),
				ELT(MOD(n,3)+1,'group','channel','bot'),MOD(n,8)+1,
				IF(MOD(n,23)=0,'hidden','published'),100+MOD(n,100000),'',IF(MOD(n,100)=0,1,0),
				'scale_fixture',DATE_SUB(NOW(),INTERVAL MOD(n,30) DAY),NOW()
			FROM (SELECT ?+n+1 AS n FROM perf_numbers WHERE ?+n+1<=?) sequence_rows`, base, base, last)
		if err != nil {
			t.Fatal(err)
		}
		_, err = a.DB.ExecContext(ctx, `INSERT INTO ts_resource_search_terms(term,resource_id,weight)
			SELECT vocabulary.term,r.id,vocabulary.weight
			FROM ts_resources r JOIN perf_terms vocabulary ON vocabulary.title=r.title
			WHERE r.id>? AND r.id<=? ORDER BY vocabulary.term,r.id`, base, last)
		if err != nil {
			t.Fatal(err)
		}
		if base%100_000 == 0 {
			t.Logf("seeded %d/%d resources", last, count)
		}
	}
	if _, err := a.DB.ExecContext(ctx, "UPDATE ts_resource_search_state SET last_resource_id=? WHERE id=1", count); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"ts_resources", "ts_resource_search_terms"} {
		rows, err := a.DB.QueryContext(ctx, "ANALYZE TABLE "+table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name, operation, messageType, message string
			if err := rows.Scan(&name, &operation, &messageType, &message); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			if strings.EqualFold(messageType, "error") {
				t.Errorf("analyze %s: %s", table, message)
			}
		}
		_ = rows.Close()
	}
	var terms int64
	if err := a.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM ts_resource_search_terms").Scan(&terms); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture term rows=%d (includes empty completion markers)", terms)
	return a
}
