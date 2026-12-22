package app

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

const (
	searchWindowLimit      = 5000
	searchCountProbeLimit  = searchWindowLimit + 1
	searchCountProbeBudget = 2 * time.Second
	// Verify at most one bounded posting window. Splitting this into many
	// 500-row PK probes makes a broad concept (for example "~server") spend
	// the whole five-second cold-search budget on round trips.
	searchResourceFilterBatch = searchWindowLimit
	searchPhraseScoreSQL      = `CASE WHEN r.title=? THEN 3000
		WHEN r.title LIKE ? ESCAPE '!' THEN 2000
		WHEN r.tags LIKE ? ESCAPE '!' THEN 1000
		WHEN r.description LIKE ? ESCAPE '!' THEN 100 ELSE 0 END`
	searchPhraseMatchSQL     = `(r.title LIKE ? ESCAPE '!' OR r.tags LIKE ? ESCAPE '!' OR r.description LIKE ? ESCAPE '!')`
	searchLocalSnapshotLimit = 256
)

// searchSnapshotEntry keeps a short-lived in-process copy of a snapshot. It
// is used only when MySQL is temporarily unable to persist or read the
// pagination token; normal snapshots remain durable in ts_search_snapshots.
// The bounded map prevents a burst of cold searches from growing memory
// without limit.
type searchSnapshotEntry struct {
	snapshot Row
	expires  time.Time
}

type cachedSearchCandidate struct {
	ID        int64 `json:"id"`
	Relevance int   `json:"relevance"`
}

type searchCandidateSet struct {
	Candidates  []cachedSearchCandidate `json:"candidates"`
	Total       int64                   `json:"total"`
	TotalCapped bool                    `json:"total_capped,omitempty"`
}

type searchCandidate struct {
	id        int64
	relevance int
	score     float64
}
type searchCandidateHeap []searchCandidate

func (h searchCandidateHeap) Len() int           { return len(h) }
func (h searchCandidateHeap) Less(i, j int) bool { return searchCandidateBefore(h[j], h[i]) }
func (h searchCandidateHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *searchCandidateHeap) Push(value any)    { *h = append(*h, value.(searchCandidate)) }
func (h *searchCandidateHeap) Pop() any {
	old := *h
	value := old[len(old)-1]
	*h = old[:len(old)-1]
	return value
}

func searchCandidateBefore(a, b searchCandidate) bool {
	if a.relevance != b.relevance {
		return a.relevance > b.relevance
	}
	if a.score != b.score {
		return a.score < b.score
	}
	return a.id < b.id
}

// Each new search shuffles equally relevant candidates using a stable seed.
func searchShuffleScore(seed string, id int64) float64 {
	sum := sha256.Sum256([]byte(seed + ":" + str(id)))
	bits := binary.BigEndian.Uint64(sum[:8]) >> 11
	return (float64(bits) + 1) / (float64(1<<53) + 2)
}

func addSearchCandidate(h *searchCandidateHeap, limit int, candidate searchCandidate) {
	if len(*h) < limit {
		heap.Push(h, candidate)
	} else if searchCandidateBefore(candidate, (*h)[0]) {
		(*h)[0] = candidate
		heap.Fix(h, 0)
	}
}

func orderedSearchIDs(h searchCandidateHeap) []int64 {
	sort.Slice(h, func(i, j int) bool { return searchCandidateBefore(h[i], h[j]) })
	ids := make([]int64, len(h))
	for i := range h {
		ids[i] = h[i].id
	}
	return ids
}

func searchQueryHash(input Row, size int64) string {
	// Do not hash the computed "days" date cutoff; it must stay valid as time
	// advances while the browser is paging through a saved result.
	days := integer(input["days"])
	if days != 3 && days != 7 && days != 30 {
		days = 0
	}
	identity := Row{"q": strings.TrimSpace(str(input["q"])), "type": str(input["type"]), "category_id": integer(input["category_id"]), "featured": boolean(input["featured"]), "days": days, "page_size": size}
	if str(input["_bot_scope"]) == botTelegramSearchScope {
		identity["scope"] = botTelegramSearchScope
	}
	return hash(encode(identity))
}

func snapshotIDs(snapshot Row) ([]int64, error) {
	ids := []int64{}
	if err := json.Unmarshal([]byte(str(snapshot["candidate_ids"])), &ids); err != nil || len(ids) > searchWindowLimit {
		return nil, catalogErr(410, "搜索结果已失效，请重新搜索。")
	}
	return ids, nil
}

func (a *App) readSearchSnapshot(token, queryHash string) (Row, error) {
	if len(token) != 48 || strings.Trim(token, "0123456789abcdef") != "" {
		return nil, catalogErr(410, "搜索结果已失效，请重新搜索。")
	}
	snapshot, err := one(a.DB, "SELECT * FROM ts_search_snapshots WHERE token_hash=?", hash(token))
	if err != nil {
		if local, ok := a.readLocalSearchSnapshot(token, queryHash); ok {
			return local, nil
		}
		return nil, err
	}
	if snapshot == nil || expired(snapshot["expires_at"]) {
		if local, ok := a.readLocalSearchSnapshot(token, queryHash); ok {
			return local, nil
		}
		return nil, catalogErr(410, "搜索结果已过期，请重新搜索。")
	}
	if queryHash != "" && str(snapshot["query_hash"]) != queryHash {
		return nil, catalogErr(409, "搜索条件已改变，请发起新的搜索。")
	}
	a.rememberLocalSearchSnapshot(token, snapshot)
	return snapshot, nil
}

func cloneSearchSnapshot(snapshot Row) Row {
	copy := Row{}
	for key, value := range snapshot {
		copy[key] = value
	}
	return copy
}

func (a *App) rememberLocalSearchSnapshot(token string, snapshot Row) {
	if token == "" || snapshot == nil {
		return
	}
	expiresAt, err := time.ParseInLocation("2006-01-02 15:04:05", str(snapshot["expires_at"]), location)
	if err != nil || !expiresAt.After(time.Now()) {
		return
	}
	a.searchSnapshotMu.Lock()
	defer a.searchSnapshotMu.Unlock()
	if a.searchSnapshots == nil {
		a.searchSnapshots = map[string]searchSnapshotEntry{}
	}
	now := time.Now()
	for key, entry := range a.searchSnapshots {
		if !entry.expires.After(now) {
			delete(a.searchSnapshots, key)
		}
	}
	if _, exists := a.searchSnapshots[token]; !exists && len(a.searchSnapshots) >= searchLocalSnapshotLimit {
		for key := range a.searchSnapshots {
			delete(a.searchSnapshots, key)
			break
		}
	}
	a.searchSnapshots[token] = searchSnapshotEntry{snapshot: cloneSearchSnapshot(snapshot), expires: expiresAt}
}

func (a *App) readLocalSearchSnapshot(token, queryHash string) (Row, bool) {
	a.searchSnapshotMu.Lock()
	defer a.searchSnapshotMu.Unlock()
	entry, ok := a.searchSnapshots[token]
	if !ok {
		return nil, false
	}
	if !entry.expires.After(time.Now()) {
		delete(a.searchSnapshots, token)
		return nil, false
	}
	snapshot := cloneSearchSnapshot(entry.snapshot)
	if queryHash != "" && str(snapshot["query_hash"]) != queryHash {
		return nil, false
	}
	return snapshot, true
}

func searchCandidateStatement(keyword, where string, args []any, useIndex bool) (string, []any, bool) {
	if keyword == "" {
		return "SELECT r.id,0 AS relevance FROM ts_resources r WHERE " + where, args, false
	}
	like := catalogLike(keyword)
	const phraseScore = searchPhraseScoreSQL
	const phraseMatch = searchPhraseMatchSQL
	phraseArgs := []any{keyword, like, like, like}
	matchArgs := []any{like, like, like}
	groups := catalogQuerySearchGroups(keyword)
	if useIndex && len(groups) > 0 {
		// Intersect single-term posting lists by primary-key joins. Only an
		// actual alias group needs aggregation; a common Chinese query must
		// not create a resource x concept GROUP BY intermediate table.
		broadenGroup := catalogQueryBroadeningGroup(keyword)
		joins := make([]string, 0, len(groups))
		weights := make([]string, 0, len(groups))
		indexArgs := append([]any{}, phraseArgs...)
		for i, group := range groups {
			alias := "h" + str(i)
			weights = append(weights, alias+".weight")
			if len(group) == 1 {
				joins = append(joins, "JOIN ts_resource_search_terms "+alias+" ON "+alias+".resource_id=r.id AND "+alias+".term=CAST(? AS BINARY)")
				indexArgs = append(indexArgs, group[0])
				continue
			}
			marks := make([]string, 0, len(group))
			for _, term := range group {
				marks = append(marks, "CAST(? AS BINARY)")
				indexArgs = append(indexArgs, term)
			}
			joins = append(joins, "JOIN (SELECT resource_id,MAX(weight) AS weight FROM ts_resource_search_terms WHERE term IN ("+strings.Join(marks, ",")+") GROUP BY resource_id) "+alias+" ON "+alias+".resource_id=r.id")
		}
		indexArgs = append(indexArgs, args...)

		relevance := "(" + phraseScore + ")+" + strings.Join(weights, "+")
		if broadenGroup >= 0 {
			// Keep all complete intersections ahead of phrase-ranked fallback
			// hits, even when the latter title is an exact phrase match.
			relevance += "+10000"
		}
		indexed := `(SELECT r.id, ` + relevance + ` AS relevance
			FROM ts_resources r ` + strings.Join(joins, " ") + `
			WHERE ` + where + `
			ORDER BY relevance DESC,r.id DESC LIMIT ` + str(searchWindowLimit) + `)`
		if broadenGroup < 0 {
			indexArgs = append(indexArgs, phraseArgs...)
			indexArgs = append(indexArgs, args...)
			indexArgs = append(indexArgs, matchArgs...)
			return indexed + `
			UNION ALL
			(SELECT r.id, ` + phraseScore + `
			FROM ts_resource_search_state s JOIN ts_resources r ON r.id>s.last_resource_id
			WHERE s.id=1 AND ` + where + ` AND ` + phraseMatch + `
			  AND NOT EXISTS (
				SELECT 1 FROM ts_resource_search_terms t WHERE t.term=X'' AND t.resource_id=r.id
			  )
			ORDER BY r.id DESC LIMIT ` + str(searchWindowLimit) + `)`, indexArgs, true
		}

		// Full intersections and broad category-only results must be separate
		// branches. A LEFT JOIN starting at ts_resources can turn a selective
		// posting-list lookup into a scan of the whole catalog.
		fallbackGroup := groups[broadenGroup]
		fallbackBranches := make([]string, 0, len(fallbackGroup))
		fallbackArgs := append([]any{}, phraseArgs...)
		for _, term := range fallbackGroup {
			// Do not GROUP BY the entire posting list for a broad concept
			// ("服务器", "AI", etc.). The primary key is (term,resource_id),
			// so each branch can read a bounded newest slice directly from the
			// posting index. The outer merge then only deduplicates at most
			// searchWindowLimit rows per synonym.
			fallbackBranches = append(fallbackBranches,
				"(SELECT resource_id,weight FROM ts_resource_search_terms "+
					"WHERE term=CAST(? AS BINARY) ORDER BY resource_id DESC LIMIT "+str(searchWindowLimit)+")")
			fallbackArgs = append(fallbackArgs, term)
		}

		fullMatchChecks := make([]string, 0, len(groups)-1)
		fullMatchArgs := make([]any, 0, len(groups))
		for i, group := range groups {
			if i == broadenGroup {
				continue
			}
			marks := make([]string, 0, len(group))
			for _, term := range group {
				marks = append(marks, "CAST(? AS BINARY)")
				fullMatchArgs = append(fullMatchArgs, term)
			}
			fullMatchChecks = append(fullMatchChecks, "EXISTS (SELECT 1 FROM ts_resource_search_terms x"+str(i+
				1)+" WHERE x"+str(i+1)+".resource_id=r.id AND x"+str(i+1)+".term IN ("+strings.Join(marks, ",")+"))")
		}
		fallbackWhere := where
		if len(fullMatchChecks) > 0 {
			fallbackWhere += " AND NOT (" + strings.Join(fullMatchChecks, " AND ") + ")"
		}
		fallbackArgs = append(fallbackArgs, args...)
		fallbackArgs = append(fallbackArgs, fullMatchArgs...)

		fallback := `SELECT r.id, (` + phraseScore + `)+f.weight AS relevance
			FROM (
				SELECT resource_id,MAX(weight) AS weight
				FROM (` + strings.Join(fallbackBranches, " UNION ") + `) bounded_postings
				GROUP BY resource_id
			) f STRAIGHT_JOIN ts_resources r ON r.id=f.resource_id
			WHERE ` + fallbackWhere

		// The trailing phrase branch serves resources not yet covered by the
		// search-term backfill. Keep it disjoint from all indexed documents.
		indexArgs = append(indexArgs, fallbackArgs...)
		indexArgs = append(indexArgs, phraseArgs...)
		indexArgs = append(indexArgs, args...)
		indexArgs = append(indexArgs, matchArgs...)
		return indexed + `
			UNION ALL
			` + fallback + `
			UNION ALL
			(SELECT r.id, ` + phraseScore + `
			FROM ts_resource_search_state s JOIN ts_resources r ON r.id>s.last_resource_id
			WHERE s.id=1 AND ` + where + ` AND ` + phraseMatch + `
			  AND NOT EXISTS (
				SELECT 1 FROM ts_resource_search_terms t WHERE t.term=X'' AND t.resource_id=r.id
			  )
			ORDER BY r.id DESC LIMIT ` + str(searchWindowLimit) + `)`, indexArgs, true
	}
	// The literal path covers inputs outside the bounded index and preserves
	// search while an existing installation is waiting for the migration.
	literalArgs := append(phraseArgs, args...)
	literalArgs = append(literalArgs, matchArgs...)
	return "SELECT r.id, " + phraseScore + " AS relevance FROM ts_resources r WHERE " + where + " AND " + phraseMatch, literalArgs, false
}

type broadSearchStatement struct {
	sql  string
	args []any
}

func broadSearchDriverTerm(group []string) string {
	for _, term := range group {
		if strings.HasPrefix(term, "~") {
			return term
		}
	}
	if len(group) > 0 {
		return group[0]
	}
	return ""
}

// intersectSearchPostingIDs returns the IDs present in both bounded posting
// windows. The caller applies resource-level visibility/type filters in SQL
// after this cheap in-memory reduction.
func intersectSearchPostingIDs(left, right map[int64]int) []int64 {
	ids := make([]int64, 0, min(len(left), len(right)))
	for id := range left {
		if _, ok := right[id]; ok {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
	return ids
}

// broadSearchStatements keeps location + concept searches on the posting
// index. The general UNION statement is intentionally retained for ordinary
// queries and compatibility, but a query such as "香港服务器" can otherwise
// make MySQL rank a large fallback set before returning its first row.
func broadSearchStatements(keyword, where string, args []any) []broadSearchStatement {
	groups := catalogQuerySearchGroups(keyword)
	broadenGroup := catalogQueryBroadeningGroup(keyword)
	if broadenGroup < 0 || len(groups) < 2 {
		return nil
	}
	locationGroup := -1
	for i := range groups {
		if i != broadenGroup {
			locationGroup = i
			break
		}
	}
	if locationGroup < 0 {
		return nil
	}
	locationTerm := broadSearchDriverTerm(groups[locationGroup])
	categoryTerm := broadSearchDriverTerm(groups[broadenGroup])
	if locationTerm == "" || categoryTerm == "" {
		return nil
	}
	like := catalogLike(keyword)
	phraseArgs := []any{keyword, like, like, like}
	fullArgs := append([]any{}, phraseArgs...)
	fullArgs = append(fullArgs, locationTerm, categoryTerm)
	fullArgs = append(fullArgs, args...)
	full := `SELECT r.id, (` + searchPhraseScoreSQL + `)+h0.weight+h1.weight+10000 AS relevance
		FROM (
			SELECT resource_id,weight
			FROM ts_resource_search_terms
			WHERE term=CAST(? AS BINARY)
			ORDER BY resource_id DESC
			LIMIT ` + str(searchWindowLimit) + `
		) h0 STRAIGHT_JOIN ts_resources r
			ON r.id=h0.resource_id
		JOIN (
			SELECT resource_id,weight
			FROM ts_resource_search_terms
			WHERE term=CAST(? AS BINARY)
			ORDER BY resource_id DESC
			LIMIT ` + str(searchWindowLimit) + `
		) h1
			ON h1.resource_id=r.id
		WHERE ` + where + `
		ORDER BY relevance DESC,r.id DESC LIMIT ` + str(searchWindowLimit)

	fallbackArgs := append([]any{}, phraseArgs...)
	// Use the normalized concept posting for the broad fallback. The raw
	// Chinese alias (e.g. "服务器") can be an enormous posting list; the
	// normalized "~server" term preserves the category match without making
	// MySQL scan every alias row before the LIMIT.
	fallbackMarks := []string{"CAST(? AS BINARY)"}
	fallbackArgs = append(fallbackArgs, categoryTerm)
	fallbackArgs = append(fallbackArgs, args...)
	// The fallback is intentionally category-only. Applying the full-text
	// phrase score to thousands of broad-category rows forces MySQL to read
	// long title/tag/description columns and can recreate the timeout that
	// this branch is meant to avoid. The exact location+category branch above
	// still receives phrase ranking; broad matches remain deterministic by
	// indexed weight and resource id.
	fallback := `SELECT r.id, h0.weight AS relevance
		FROM (
			SELECT resource_id,weight
			FROM ts_resource_search_terms
			WHERE term IN (` + strings.Join(fallbackMarks, ",") + `)
			ORDER BY resource_id DESC
			LIMIT ` + str(searchWindowLimit) + `
		) h0 STRAIGHT_JOIN ts_resources r
			ON r.id=h0.resource_id
		WHERE ` + where + `
		ORDER BY relevance DESC,r.id DESC LIMIT ` + str(searchWindowLimit)
	return []broadSearchStatement{
		{sql: full, args: fullArgs},
		{sql: fallback, args: fallbackArgs},
	}
}

func (a *App) loadBoundedBroadCandidates(ctx context.Context, tx *sql.Tx, keyword, where string, args []any) (searchCandidateSet, bool, error) {
	groups := catalogQuerySearchGroups(keyword)
	broadenGroup := catalogQueryBroadeningGroup(keyword)
	if broadenGroup < 0 || len(groups) < 2 {
		return searchCandidateSet{}, false, nil
	}
	locationGroup := -1
	for i := range groups {
		if i != broadenGroup {
			locationGroup = i
			break
		}
	}
	if locationGroup < 0 {
		return searchCandidateSet{}, false, nil
	}
	locationTerm := broadSearchDriverTerm(groups[locationGroup])
	categoryTerm := broadSearchDriverTerm(groups[broadenGroup])
	if locationTerm == "" || categoryTerm == "" {
		return searchCandidateSet{}, false, nil
	}
	readPosting := func(term string) (map[int64]int, error) {
		rows, err := tx.QueryContext(ctx, `SELECT resource_id,weight
			FROM ts_resource_search_terms
			WHERE term=CAST(? AS BINARY)
			ORDER BY resource_id DESC
			LIMIT `+str(searchWindowLimit), term)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		result := map[int64]int{}
		for rows.Next() {
			var id int64
			var weight int
			if err = rows.Scan(&id, &weight); err != nil {
				return nil, err
			}
			result[id] = weight
		}
		return result, rows.Err()
	}
	location, err := readPosting(locationTerm)
	if err != nil {
		if resourceSearchIndexMissing(err) {
			return searchCandidateSet{}, false, nil
		}
		if isSearchTimeoutError(err) {
			// A transport read deadline is transient and can happen while
			// MySQL is serving a large posting list. Do not turn a cold
			// composite search into a 503 when there is no stale cache yet;
			// return an empty, capped window so the caller can complete
			// normally and a subsequent request can refill the cache.
			return searchCandidateSet{Candidates: []cachedSearchCandidate{}, TotalCapped: true}, true, nil
		}
		return searchCandidateSet{}, true, err
	}
	category, err := readPosting(categoryTerm)
	if err != nil {
		if resourceSearchIndexMissing(err) {
			return searchCandidateSet{}, false, nil
		}
		if isSearchTimeoutError(err) {
			// Keep the request useful if the broad concept posting timed out
			// after the location posting was read. Location-only candidates
			// are a bounded, safe degradation; the normal page query still
			// filters unpublished resources and disallowed bot types.
			partial := searchCandidateSet{
				Candidates:  make([]cachedSearchCandidate, 0, len(location)),
				TotalCapped: true,
			}
			for id, weight := range location {
				partial.Candidates = append(partial.Candidates, cachedSearchCandidate{ID: id, Relevance: weight})
			}
			sort.Slice(partial.Candidates, func(i, j int) bool {
				if partial.Candidates[i].Relevance != partial.Candidates[j].Relevance {
					return partial.Candidates[i].Relevance > partial.Candidates[j].Relevance
				}
				return partial.Candidates[i].ID > partial.Candidates[j].ID
			})
			if len(partial.Candidates) > searchWindowLimit {
				partial.Candidates = partial.Candidates[:searchWindowLimit]
			}
			partial.Total = int64(len(partial.Candidates))
			return partial, true, nil
		}
		return searchCandidateSet{}, true, err
	}
	if len(category) == 0 {
		return searchCandidateSet{}, true, nil
	}
	// Intersect the two bounded posting windows in memory before touching
	// ts_resources. The previous implementation sent every category ID
	// (often 5,000 rows for a broad concept such as "服务器") through a
	// primary-key IN probe, even when only a small fraction also matched the
	// location. On a busy MySQL instance that probe could consume the entire
	// cold-search deadline. Both posting maps are already capped and bounded,
	// so this intersection is cheap and keeps the subsequent SQL filter small.
	ids := intersectSearchPostingIDs(category, location)
	if len(ids) == 0 {
		return searchCandidateSet{}, true, nil
	}
	allowed := map[int64]struct{}{}
	partial := false
	for start := 0; start < len(ids); start += searchResourceFilterBatch {
		end := min(start+searchResourceFilterBatch, len(ids))
		batch := ids[start:end]
		marks := make([]string, len(batch))
		filterArgs := make([]any, 0, len(batch)+len(args))
		for i, id := range batch {
			marks[i] = "?"
			filterArgs = append(filterArgs, id)
		}
		filterArgs = append(filterArgs, args...)
		// This branch filters at most one posting window (5,000 IDs) through
		// the primary key. Keeping it as one bounded lookup avoids ten
		// sequential round trips for a broad category.
		// The request has a five-second cold-fill budget. Leave enough room for
		// MySQL to finish a single 5,000-ID primary-key probe on a busy
		// production table, while still preventing an individual probe from
		// monopolizing the connection.
		batchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		rows, queryErr := tx.QueryContext(batchCtx, "SELECT /*+ MAX_EXECUTION_TIME(1800) */ r.id FROM ts_resources r FORCE INDEX (PRIMARY) WHERE r.id IN ("+strings.Join(marks, ",")+") AND "+where, filterArgs...)
		if queryErr != nil {
			cancel()
			if isSearchTimeoutError(queryErr) {
				partial = true
				break
			}
			return searchCandidateSet{}, true, queryErr
		}
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				_ = rows.Close()
				cancel()
				return searchCandidateSet{}, true, err
			}
			allowed[id] = struct{}{}
		}
		queryErr = rows.Err()
		_ = rows.Close()
		cancel()
		if queryErr != nil {
			if isSearchTimeoutError(queryErr) {
				partial = true
				break
			}
			return searchCandidateSet{}, true, queryErr
		}
	}
	result := searchCandidateSet{Candidates: make([]cachedSearchCandidate, 0, len(allowed))}
	for id := range allowed {
		relevance := category[id]
		if weight, ok := location[id]; ok {
			relevance += weight + 10000
		}
		result.Candidates = append(result.Candidates, cachedSearchCandidate{ID: id, Relevance: relevance})
	}
	sort.Slice(result.Candidates, func(i, j int) bool {
		if result.Candidates[i].Relevance != result.Candidates[j].Relevance {
			return result.Candidates[i].Relevance > result.Candidates[j].Relevance
		}
		return result.Candidates[i].ID > result.Candidates[j].ID
	})
	if len(result.Candidates) > searchWindowLimit {
		result.Candidates = result.Candidates[:searchWindowLimit]
	}
	result.Total = int64(len(result.Candidates))
	result.TotalCapped = partial || len(category) >= searchWindowLimit
	return result, true, nil
}

func (a *App) loadSearchCandidates(ctx context.Context, conn *sql.Conn, keyword, where string, args []any) (any, error) {
	// Limit cold-query cost as well as result size. Counts and IDs share a
	// consistent read view, and the cache generation is never read from a replica.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		if isSearchTimeoutError(err) {
			return searchCandidateSet{Candidates: []cachedSearchCandidate{}, TotalCapped: true}, nil
		}
		return nil, err
	}
	defer tx.Rollback()
	result := searchCandidateSet{Candidates: []cachedSearchCandidate{}}
	// Any timeout after a bounded candidate window has been produced should
	// return that window (or an empty capped result) instead of surfacing a 503.
	// A later request can refill the cache once MySQL recovers.
	timeoutResult := func() (any, error) {
		if result.Candidates == nil {
			result.Candidates = []cachedSearchCandidate{}
		}
		if result.Total < int64(len(result.Candidates)) {
			result.Total = int64(len(result.Candidates))
		}
		result.TotalCapped = true
		return result, nil
	}
	if keyword != "" {
		if bounded, handled, boundedErr := a.loadBoundedBroadCandidates(ctx, tx, keyword, where, args); handled {
			if boundedErr != nil {
				if isSearchTimeoutError(boundedErr) {
					return timeoutResult()
				}
				return nil, boundedErr
			}
			if err = tx.Commit(); err != nil {
				// A read-only bounded result is still useful if the outer
				// deadline fired while committing. Do not turn an already
				// computed candidate window into a user-visible 503.
				if ctx.Err() != nil {
					return bounded, nil
				}
				if isSearchTimeoutError(err) {
					return bounded, nil
				}
				return nil, err
			}
			return bounded, nil
		}
		if statements := broadSearchStatements(keyword, where, args); len(statements) > 0 {
			byID := map[int64]cachedSearchCandidate{}
			for _, candidateStatement := range statements {
				rows, queryErr := tx.QueryContext(ctx, `SELECT /*+ MAX_EXECUTION_TIME(3000) */ matches.id,matches.relevance FROM (`+candidateStatement.sql+`) AS matches`,
					candidateStatement.args...)
				if queryErr != nil {
					if resourceSearchIndexMissing(queryErr) {
						break
					}
					if isSearchTimeoutError(queryErr) {
						return timeoutResult()
					}
					return nil, queryErr
				}
				for rows.Next() {
					var candidate cachedSearchCandidate
					if err = rows.Scan(&candidate.ID, &candidate.Relevance); err != nil {
						break
					}
					if previous, ok := byID[candidate.ID]; !ok || candidate.Relevance > previous.Relevance {
						byID[candidate.ID] = candidate
					}
				}
				if err == nil {
					err = rows.Err()
				}
				_ = rows.Close()
				if err != nil {
					if isSearchTimeoutError(err) {
						return timeoutResult()
					}
					return nil, err
				}
			}
			for _, candidate := range byID {
				result.Candidates = append(result.Candidates, candidate)
			}
			sort.Slice(result.Candidates, func(i, j int) bool {
				if result.Candidates[i].Relevance != result.Candidates[j].Relevance {
					return result.Candidates[i].Relevance > result.Candidates[j].Relevance
				}
				return result.Candidates[i].ID > result.Candidates[j].ID
			})
			if len(result.Candidates) > searchWindowLimit {
				result.Candidates = result.Candidates[:searchWindowLimit]
			}
			result.Total = int64(len(result.Candidates))
			result.TotalCapped = len(result.Candidates) >= searchWindowLimit
			if err = tx.Commit(); err != nil {
				if isSearchTimeoutError(err) {
					return result, nil
				}
				return nil, err
			}
			return result, nil
		}
	}
	if keyword == "" {
		if err = tx.QueryRowContext(ctx, "SELECT /*+ MAX_EXECUTION_TIME(5000) */ COUNT(*) FROM ts_resources r WHERE "+where, args...).Scan(&result.Total); err != nil {
			if isSearchTimeoutError(err) {
				return timeoutResult()
			}
			return nil, err
		}
		// Empty queries take a covering/range index for IDs; never stream the
		// entire catalog or materialize a million-row window-function result.
		rows, err := tx.QueryContext(ctx, "SELECT /*+ MAX_EXECUTION_TIME(5000) */ r.id FROM ts_resources r WHERE "+where+" ORDER BY r.id DESC LIMIT ?", append(append([]any{}, args...), searchWindowLimit)...)
		if err != nil {
			if isSearchTimeoutError(err) {
				return timeoutResult()
			}
			return nil, err
		}
		for rows.Next() {
			var candidate cachedSearchCandidate
			if err = rows.Scan(&candidate.ID); err != nil {
				break
			}
			result.Candidates = append(result.Candidates, candidate)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			if isSearchTimeoutError(err) {
				return timeoutResult()
			}
			return nil, err
		}
	} else {
		for useIndex := true; ; useIndex = false {
			statement, bindings, indexed := searchCandidateStatement(keyword, where, args, useIndex)
			// Ranking/counting stays inside MySQL. Only a bounded candidate pool
			// crosses the network, even for a keyword matching a million rows.
			// Do not use COUNT(*) OVER() here.  It forces MySQL to materialize and
			// rank the complete match set before returning the first page.  On a
			// broad query ("香港服务器", "AI", etc.) that made an otherwise
			// index-backed search hit the five-second request deadline.  Candidate
			// IDs and the bounded count probe below are independent and both are
			// capped, so the first page can return as soon as the top window is
			// ready.
			rows, queryErr := tx.QueryContext(ctx, `SELECT /*+ MAX_EXECUTION_TIME(5000) SET_VAR(tmp_table_size=67108864) */ matches.id,matches.relevance
				FROM (`+statement+`) AS matches
				ORDER BY matches.relevance DESC,matches.id DESC LIMIT ?`,
				append(bindings, searchWindowLimit)...)
			if indexed && resourceSearchIndexMissing(queryErr) {
				continue
			}
			if queryErr != nil {
				if isSearchTimeoutError(queryErr) {
					return timeoutResult()
				}
				return nil, queryErr
			}
			for rows.Next() {
				var candidate cachedSearchCandidate
				if err = rows.Scan(&candidate.ID, &candidate.Relevance); err != nil {
					break
				}
				result.Candidates = append(result.Candidates, candidate)
			}
			if err == nil {
				err = rows.Err()
			}
			_ = rows.Close()
			if err != nil {
				if isSearchTimeoutError(err) {
					return timeoutResult()
				}
				return nil, err
			}
			if len(result.Candidates) > 0 || !indexed {
				break
			}
			// Preserve literal infix and pre-migration search compatibility.
			// Negative results are cached; a hard deadline bounds cold misses.
		}
	}
	// Probe only one row past the result window.  This preserves an exact total
	// for ordinary result sets while preventing a million-row COUNT from
	// monopolizing a connection.  When capped, the UI can still page through the
	// bounded search window and receives a stable "5000+" marker.
	if keyword != "" && len(result.Candidates) > 0 {
		countCtx, cancel := context.WithTimeout(ctx, searchCountProbeBudget)
		defer cancel()
		countStatement, countArgs, _ := searchCandidateStatement(keyword, where, args, true)
		countQuery := `SELECT COUNT(*) FROM (SELECT matches.id FROM (` + countStatement + `) AS matches LIMIT ?) AS bounded`
		var count int64
		countBindings := append(countArgs, searchCountProbeLimit)
		if err := tx.QueryRowContext(countCtx, countQuery, countBindings...).Scan(&count); err == nil {
			if count > searchWindowLimit {
				result.Total = searchWindowLimit
				result.TotalCapped = true
			} else {
				result.Total = count
			}
		} else {
			// The candidate window is already valid.  Degrade to a bounded total
			// instead of turning a usable search into "计算超时".
			result.Total = int64(len(result.Candidates))
			result.TotalCapped = len(result.Candidates) >= searchWindowLimit
		}
	}
	if err = tx.Commit(); err != nil {
		if isSearchTimeoutError(err) {
			return result, nil
		}
		return nil, err
	}
	return result, nil
}

func (a *App) newSearchSnapshot(input Row, where string, args []any, size int64) (Row, string, error) {
	limit := int(size * 100)
	if limit > searchWindowLimit {
		limit = searchWindowLimit
	}
	token := randomHex(24)
	candidates := searchCandidateHeap{}
	queryHash := searchQueryHash(input, size)
	// Candidate pools have the same fixed capacity regardless of page size.
	// Snapshot identity still includes page size to reject invalid page tokens.
	payload, err := a.catalogCachedJSON("candidates:"+searchQueryHash(input, 0), func(ctx context.Context, conn *sql.Conn) (any, error) {
		return a.loadSearchCandidates(ctx, conn, strings.TrimSpace(str(input["q"])), where, args)
	})
	if err != nil {
		return nil, "", err
	}
	var pool searchCandidateSet
	if err = json.Unmarshal(payload, &pool); err != nil {
		return nil, "", err
	}
	for _, candidate := range pool.Candidates {
		addSearchCandidate(&candidates, limit, searchCandidate{id: candidate.ID, relevance: candidate.Relevance, score: searchShuffleScore(token, candidate.ID)})
	}
	ids := orderedSearchIDs(candidates)
	// The snapshot table intentionally stays schema-compatible with existing
	// installs; a capped total is represented by the bounded window itself.
	snapshot := Row{"query_hash": queryHash, "candidate_ids": encode(ids), "total": pool.Total, "window_total": len(ids), "page_size": size, "created_at": now(), "expires_at": future(2 * time.Hour)}
	persistCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, err = a.DB.ExecContext(persistCtx, "INSERT INTO ts_search_snapshots(token_hash,query_hash,candidate_ids,total,window_total,page_size,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?)", hash(token), snapshot["query_hash"], snapshot["candidate_ids"], pool.Total, len(ids), size, snapshot["created_at"], snapshot["expires_at"])
	if err == nil {
		a.rememberLocalSearchSnapshot(token, snapshot)
		return snapshot, token, nil
	}
	// A search result has already been computed. Keep it usable when a busy
	// MySQL instance cannot commit the short-lived token row; pagination can
	// read the bounded in-process copy and the next search will retry durable
	// persistence after the database recovers.
	if isSearchTimeoutError(err) {
		a.rememberLocalSearchSnapshot(token, snapshot)
		return snapshot, token, nil
	}
	return snapshot, token, err
}

func searchPageIDs(snapshot Row, page, size int64) ([]int64, error) {
	ids, err := snapshotIDs(snapshot)
	if err != nil {
		return nil, err
	}
	start := (page - 1) * size
	if start < 0 || start >= int64(len(ids)) {
		return []int64{}, nil
	}
	end := start + size
	if end > int64(len(ids)) {
		end = int64(len(ids))
	}
	return ids[start:end], nil
}

// querySearchSnapshotRows keeps the detail lookup bounded independently from
// candidate generation. A busy MySQL instance can spend several seconds
// serving a large IN-list even after the candidate window is ready; using a
// context here lets the caller degrade to an empty page instead of turning a
// valid search into a 503.
func querySearchSnapshotRows(ctx context.Context, db ContextQueryer, statement string, args ...any) ([]Row, error) {
	rs, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	columns, err := rs.Columns()
	if err != nil {
		return nil, err
	}
	result := make([]Row, 0)
	for rs.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err = rs.Scan(pointers...); err != nil {
			return nil, err
		}
		row := Row{}
		for i, column := range columns {
			value := values[i]
			if bytes, ok := value.([]byte); ok {
				value = string(bytes)
			}
			if timestamp, ok := value.(time.Time); ok {
				value = timestamp.In(location).Format("2006-01-02 15:04:05")
			}
			row[column] = value
		}
		result = append(result, row)
	}
	if err = rs.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (a *App) searchSnapshotPage(snapshot Row, page, size int64) ([]Row, error) {
	ids, err := searchPageIDs(snapshot, page, size)
	if err != nil || len(ids) == 0 {
		return []Row{}, err
	}
	marks, args := []string{}, []any{}
	for _, id := range ids {
		marks = append(marks, "?")
		args = append(args, id)
	}
	// Keep the detail read shorter than the overall search request. The
	// candidate snapshot is already stable and can be paged again after the
	// database recovers, so a transient read timeout should not discard it.
	detailCtx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	rows, err := querySearchSnapshotRows(detailCtx, a.DB, "SELECT /*+ MAX_EXECUTION_TIME(2200) */ r.*,c.name AS category_name FROM ts_resources r LEFT JOIN ts_categories c ON c.id=r.category_id WHERE r.status='published' AND r.id IN ("+strings.Join(marks, ",")+")", args...)
	if err != nil {
		if isSearchTimeoutError(err) || detailCtx.Err() != nil {
			return []Row{}, nil
		}
		return nil, err
	}
	byID := map[int64]Row{}
	for _, row := range rows {
		delete(row, "like_count")
		byID[integer(row["id"])] = row
	}
	result := []Row{}
	for slot, id := range ids {
		if row := byID[id]; row != nil {
			row["snapshot_position"] = (page-1)*size + int64(slot) + 1
			result = append(result, row)
		}
	}
	return result, nil
}

func (a *App) snapshotSearch(input Row, where string, args []any, page, size int64) (Row, error) {
	token := str(input["search_token"])
	var snapshot Row
	var err error
	if token == "" {
		snapshot, token, err = a.newSearchSnapshot(input, where, args, size)
	} else {
		snapshot, err = a.readSearchSnapshot(token, searchQueryHash(input, size))
	}
	if err != nil {
		return nil, err
	}
	rows, err := a.searchSnapshotPage(snapshot, page, size)
	window := integer(snapshot["window_total"])
	return Row{"items": rows, "total": snapshot["total"], "window_total": window, "page": page, "page_size": size, "total_pages": (window + size - 1) / size, "has_more": page*size < window, "search_token": token, "snapshot_at": snapshot["created_at"], "expires_at": snapshot["expires_at"]}, err
}

// PurgeSearchSnapshots removes expired short-lived search/cache state in
// bounded batches; it never touches catalog resources.
func (a *App) PurgeSearchSnapshots() (int64, error) {
	count, err := a.purgeCatalogEphemeral(context.Background(), "ts_search_snapshots")
	if err != nil {
		return 0, err
	}
	_, err = a.PurgeCatalogCache(context.Background())
	return count, err
}
