package app

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func matchesCatalogKeywordGroups(keyword string, terms map[string]int) bool {
	groups := catalogQuerySearchGroups(keyword)
	if len(groups) == 0 {
		return false
	}
	for _, group := range groups {
		if !slices.ContainsFunc(group, func(term string) bool { return terms[term] > 0 }) {
			return false
		}
	}
	return true
}

func TestCatalogKeywordExplicitHashtags(t *testing.T) {
	description := strings.Repeat("普通介绍内容。", 100) +
		" #筷子监听 #TG监听 #关键词监听 #关键字监听工具 #关键字监听助手 #监听助手"
	row := Row{
		"title":       "香港 Cloud VPS 中文交流群",
		"description": description,
		"tags":        catalogMetadataTags("香港 Cloud VPS 中文交流群", description, ""),
	}
	terms := catalogResourceSearchTerms(row)
	for _, query := range []string{"筷子监听", "TG监听", "关键词监听", "关键字监听工具", "关键字监听助手", "监听助手", "香港服务器"} {
		if !matchesCatalogKeywordGroups(query, terms) {
			t.Errorf("query %q must match title or explicit hashtags: groups=%v terms=%v", query, catalogQuerySearchGroups(query), terms)
		}
	}
	if terms["筷子监听"] != 9 || terms["关键"] != 9 {
		t.Fatalf("explicit hashtags should have tag weight: %v", terms)
	}
}

func TestCatalogKeywordHashtagsBeyondStoredTagLimit(t *testing.T) {
	description := strings.Repeat("普通介绍。", 120) + " #量子通信研究"
	// No room remains in the SQL tags column, but the original metadata still
	// provides the explicit label to the search index.
	tags := catalogMetadataTags("", description, strings.Repeat("原", 255))
	if strings.Contains(tags, "量子") {
		t.Fatalf("test must exercise a hashtag omitted from the stored tags")
	}
	terms := catalogResourceSearchTerms(Row{
		"title":       "开放研究频道",
		"tags":        tags,
		"description": description,
	})
	if !matchesCatalogKeywordGroups("量子通信", terms) {
		t.Fatalf("hashtag omitted from tags must remain searchable: %v", terms)
	}
}

func TestCatalogKeywordPrimaryTermsBeforePrefixes(t *testing.T) {
	var title, description strings.Builder
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&title, "keywordlong%d ", i)
	}
	title.WriteString("VPS")
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&description, "#tag%02d ", i)
	}
	description.WriteString("#" + strings.Repeat("超", 100))
	terms := catalogResourceSearchTerms(Row{
		"title":       title.String(),
		"tags":        "人工分类",
		"description": description.String(),
	})
	for _, query := range []string{"服务器", "tag00", "人工分类"} {
		if !matchesCatalogKeywordGroups(query, terms) {
			t.Fatalf("primary keyword %q lost to weak prefixes: %v", query, terms)
		}
	}
	if len(terms) > catalogResourceTermLimit {
		t.Fatalf("too many index terms: %d", len(terms))
	}
	for term := range terms {
		if len(term) > catalogTermByteLimit {
			t.Fatalf("oversized index term: %q", term)
		}
	}
}

func TestCatalogKeywordManyChineseHashtagsKeepSearchableBigrams(t *testing.T) {
	var description strings.Builder
	description.WriteString(strings.Repeat("普通介绍。", 120))
	description.WriteString(" #量子通信研究")
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&description, " #%c理论研究", rune('一'+i))
	}
	terms := catalogResourceSearchTerms(Row{
		"title":       "研究社区",
		"description": description.String(),
	})
	if !matchesCatalogKeywordGroups("量子通信", terms) {
		t.Fatalf("many Chinese labels must not crowd out all searchable bigrams: %v", terms)
	}
	if len(terms) > catalogResourceTermLimit {
		t.Fatalf("too many index terms: %d", len(terms))
	}
}

func TestCatalogKeywordPreservesOriginalTitleQuota(t *testing.T) {
	var title, tags, description strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&title, "t%02d ", i)
	}
	for i := 0; i < 24; i++ {
		fmt.Fprintf(&tags, "m%02d,", i)
	}
	for i := 0; i < 16; i++ {
		fmt.Fprintf(&description, "u%02d ", i)
	}
	description.WriteString(strings.Repeat("普通介绍。", 120))
	for i := 0; i < 24; i++ {
		fmt.Fprintf(&description, " #h%02d", i)
	}
	terms := catalogResourceSearchTerms(Row{
		"title":       strings.TrimSpace(title.String()),
		"tags":        tags.String(),
		"description": description.String(),
	})
	for _, query := range []string{"t00", "t39", "m23", "h00"} {
		if !matchesCatalogKeywordGroups(query, terms) {
			t.Errorf("important title/manual/explicit keyword %q missing: %v", query, terms)
		}
	}
	if len(terms) > catalogResourceTermLimit {
		t.Fatalf("too many index terms: %d", len(terms))
	}
}

func TestCatalogKeywordMatching(t *testing.T) {
	for _, tc := range []struct {
		query string
		title string
		want  bool
	}{
		{"香港服务器", "Hong-Kong Cloud VPS", true},
		{"香港服务器", "新加坡 VPS", false},
		{"香港服务器", "Hong Kong music video", false},
		{"ＨＫ－ＣＤＮ", "香港內容傳遞網路", true},
		{"香港安全CDN", "HK 安全 Content Delivery Network", true},
		{"香港安全CDN", "HK CDN", false},
		{"TLS 证书", "SSL Certificate", true},
		{"Domain", "臺灣網域服務", true},
		{"ＶＰＳ", "虚拟专用服务器", true},
		{"vps", "虚擬伺服器維護與通用 server", false},
		{"serv", "server toolkit", true},
		{"hong", "Hong Kong VPS", true},
		{"flask 教學", "Flask 教程", true},
		{"流体动力", "工程流体动力分析", true},
		{"流体动力", "流体教程", false},
		{"日本猫", "Japan Video", false},
		{"日本猫", "日本猫 视频", true},
		{"看视频", "在线看视频", true},
		{"买域名", "在线买域名", true},
		{"买域名", "卖域名", false},
		{"C++教程", "Ｃ＋＋１７ 教程", true},
		{"C++教程", "C#教程", false},
		{"C#教程", "C#教程 进阶", true},
		{"C语言", "C 语言 入门", true},
		{"C语言", "Go语言 入门", false},
		{"HK", "HKC benchmark", false},
	} {
		t.Run(tc.query+"/"+tc.title, func(t *testing.T) {
			terms := catalogResourceSearchTerms(Row{"title": tc.title})
			if got := matchesCatalogKeywordGroups(tc.query, terms); got != tc.want {
				t.Fatalf("matched=%t, want %t, groups=%v terms=%v", got, tc.want, catalogQuerySearchGroups(tc.query), terms)
			}
		})
	}
}

func TestCatalogKeywordWeightsAndLimits(t *testing.T) {
	terms := catalogResourceSearchTerms(Row{
		"title":       "Hong Kong Server 收录示例",
		"description": "香港服务器 海运",
		"tags":        "服务器, 数据中心",
		"url":         "https://t.me/+NeverIndexThisInviteCode",
	})
	if terms["服务器"] != 9 || terms["server"] != 8 || terms["~server"] >= terms["服务器"] ||
		terms["~server"] <= terms["海运"] || terms["海运"] != 2 {
		t.Fatalf("field weights invalid: %v", terms)
	}
	if matchesCatalogKeywordGroups("NeverIndexThisInviteCode", terms) {
		t.Fatalf("private invite URL leaked into indexed metadata")
	}
	large := strings.Repeat(" 流体动力分析 工程 数学统计 用户帮助 环境数据 ", 1000)
	terms = catalogResourceSearchTerms(Row{"title": large, "description": large, "tags": large})
	if len(terms) == 0 || len(terms) > catalogResourceTermLimit {
		t.Fatalf("resource term count=%d", len(terms))
	}
	for term := range terms {
		if len(term) > catalogTermByteLimit {
			t.Fatalf("out-of-range term %q", term)
		}
	}
	for _, unusable := range []string{"", "１", "云", "✨", "the and", "tokaa tokab tokac tokad tokae tokaf tokag tokah tokai tokaj tokak tokal tokam"} {
		if groups := catalogQuerySearchGroups(unusable); len(groups) > 0 {
			t.Errorf("%q should fall back to literal search; groups=%v", unusable, groups)
		}
	}
	if groups := catalogQuerySearchGroups("HK 香港 Hong Kong"); len(groups) != 1 || !slices.Contains(groups[0], "~hong-kong") {
		t.Errorf("aliases should share one concept group: %v", groups)
	}
}

func TestCatalogQueryBroadeningGroup(t *testing.T) {
	for _, tc := range []struct {
		query string
		group int
	}{
		{"香港服务器", 1},
		{"香港 VPS", 1},
		{"服务器", -1},
		{"香港安全CDN", -1},
		{"香港日本服务器", 2},
		{"香港日本服务器CDN", -1},
	} {
		if got := catalogQueryBroadeningGroup(tc.query); got != tc.group {
			t.Errorf("broadening group for %q = %d, want %d (groups=%v)", tc.query, got, tc.group, catalogQuerySearchGroups(tc.query))
		}
	}
}

func TestCatalogQuerySplitsCompositePhrases(t *testing.T) {
	tests := []struct {
		name         string
		query        string
		wantGroups   int
		wantBroaden  bool
		wantConcepts []string
	}{
		{
			name:         "adjacent Chinese location and category",
			query:        "香港服务器",
			wantGroups:   2,
			wantBroaden:  true,
			wantConcepts: []string{"~hong-kong", "~server"},
		},
		{
			name:         "traditional spelling with punctuation",
			query:        "香港、伺服器",
			wantGroups:   2,
			wantBroaden:  true,
			wantConcepts: []string{"~hong-kong", "~server"},
		},
		{
			name:         "Chinese location and Latin category",
			query:        "香港 VPS",
			wantGroups:   2,
			wantBroaden:  true,
			wantConcepts: []string{"~hong-kong", "~vps"},
		},
		{
			name:         "Latin location and Chinese category",
			query:        "Hong Kong服务器",
			wantGroups:   2,
			wantBroaden:  true,
			wantConcepts: []string{"~hong-kong", "~server"},
		},
		{
			name:         "extra Chinese qualifier stays required",
			query:        "香港服务器租用",
			wantGroups:   3,
			wantBroaden:  false,
			wantConcepts: []string{"~hong-kong", "~server"},
		},
		{
			name:         "multiple locations and a category",
			query:        "香港日本服务器",
			wantGroups:   3,
			wantBroaden:  true,
			wantConcepts: []string{"~hong-kong", "~japan", "~server"},
		},
		{
			name:         "multiple categories cannot broaden",
			query:        "香港VPS服务器",
			wantGroups:   3,
			wantBroaden:  false,
			wantConcepts: []string{"~hong-kong", "~vps", "~server"},
		},
		{
			name:         "mixed alphanumeric qualifier",
			query:        "香港VPS2核",
			wantGroups:   3,
			wantBroaden:  false,
			wantConcepts: []string{"~hong-kong"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			groups := catalogQuerySearchGroups(tc.query)
			if len(groups) != tc.wantGroups {
				t.Fatalf("query groups=%v (%d), want %d", groups, len(groups), tc.wantGroups)
			}
			if got := catalogQueryBroadeningGroup(tc.query) >= 0; got != tc.wantBroaden {
				t.Fatalf("broadening=%t, want %t; groups=%v", got, tc.wantBroaden, groups)
			}
			for _, concept := range tc.wantConcepts {
				if !slices.ContainsFunc(groups, func(group []string) bool { return slices.Contains(group, concept) }) {
					t.Errorf("concept %q missing from query groups %v", concept, groups)
				}
			}
		})
	}
}

func TestCatalogQueryNormalizationKeepsEquivalentSplit(t *testing.T) {
	queries := []string{
		"香港服务器",
		"香港 服务器",
		"香港/服务器",
		"香港—服务器",
		"香港\t伺服器",
		"香港\u3000服務器",
	}
	want := catalogQuerySearchGroups(queries[0])
	concepts := func(groups [][]string) []string {
		out := []string{}
		for _, group := range groups {
			for _, term := range group {
				if strings.HasPrefix(term, "~") {
					out = append(out, term)
					break
				}
			}
		}
		return out
	}
	wantConcepts := concepts(want)
	for _, query := range queries[1:] {
		got := catalogQuerySearchGroups(query)
		if len(got) != len(want) || !reflect.DeepEqual(concepts(got), wantConcepts) {
			t.Errorf("query %q split differently: got %v, want concepts %v", query, got, wantConcepts)
		}
	}
}

func TestCatalogBroadeningUsesSeparatePostingFallback(t *testing.T) {
	statement, args, indexed := searchCandidateStatement(
		"香港服务器",
		"r.status=? AND r.category_id=?",
		[]any{"published", int64(7)},
		true,
	)
	if !indexed {
		t.Fatal("composite query should use the term index")
	}
	if strings.Contains(strings.ToUpper(statement), "LEFT JOIN") {
		t.Fatal("broadening must not turn the resource table into the outer join driver")
	}
	if strings.Count(statement, "UNION ALL") != 2 {
		t.Fatalf("broadening should have full, fallback, and backfill branches: %s", statement)
	}
	if !strings.Contains(statement, "f STRAIGHT_JOIN ts_resources r") ||
		!strings.Contains(statement, "GROUP BY resource_id") ||
		!strings.Contains(statement, "NOT (EXISTS") {
		t.Fatalf("fallback should read grouped category postings and exclude complete matches: %s", statement)
	}
	if got := strings.Count(statement, "?"); got != len(args) {
		t.Fatalf("statement has %d placeholders but %d bindings", got, len(args))
	}
	if !strings.Contains(statement, "+10000 AS relevance") {
		t.Fatal("full intersections should rank before category-only fallback results")
	}

	keyword := "香港服务器"
	like := catalogLike(keyword)
	phraseArgs := []any{keyword, like, like, like}
	groups := catalogQuerySearchGroups(keyword)
	wantArgs := append([]any{}, phraseArgs...)
	for _, group := range []int{0, 1} {
		for _, term := range groups[group] {
			wantArgs = append(wantArgs, term)
		}
	}
	wantArgs = append(wantArgs, "published", int64(7))
	wantArgs = append(wantArgs, phraseArgs...)
	for _, term := range groups[1] {
		wantArgs = append(wantArgs, term)
	}
	wantArgs = append(wantArgs, "published", int64(7))
	for _, term := range groups[0] {
		wantArgs = append(wantArgs, term)
	}
	wantArgs = append(wantArgs, phraseArgs...)
	wantArgs = append(wantArgs, "published", int64(7), like, like, like)
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("branch binding order changed:\n got %#v\nwant %#v", args, wantArgs)
	}
}

func TestCatalogBroadSearchFallbackBoundsBroadPosting(t *testing.T) {
	statements := broadSearchStatements("香港服务器", "r.status='published'", nil)
	if len(statements) != 2 {
		t.Fatalf("expected full and fallback branches, got %d", len(statements))
	}
	full := statements[0].sql
	if strings.Count(full, "SELECT resource_id,weight") != 2 ||
		strings.Count(full, "ORDER BY resource_id DESC") != 2 ||
		!strings.Contains(full, "LIMIT "+str(searchWindowLimit)) {
		t.Fatalf("full intersection must cap both posting scans: %s", full)
	}
	fallback := statements[1].sql
	if !strings.Contains(fallback, "SELECT resource_id,weight") ||
		!strings.Contains(fallback, "ORDER BY resource_id DESC") ||
		!strings.Contains(fallback, "LIMIT "+str(searchWindowLimit)) {
		t.Fatalf("broad fallback must cap the posting scan: %s", fallback)
	}
	if strings.Contains(fallback, "FROM ts_resource_search_terms h0 STRAIGHT_JOIN") {
		t.Fatal("broad fallback must not scan the complete posting list before LIMIT")
	}
}
