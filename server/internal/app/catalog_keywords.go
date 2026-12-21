package app

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	catalogResourceTermLimit = 96
	catalogQueryGroupLimit   = 12
	catalogTermByteLimit     = 100
	catalogPrefixLimit       = 8
)

type catalogConcept struct {
	key     string
	aliases []string
	broader []string
}

// Each group represents one concept. A broader term is indexed on a resource,
// but is never added when a user explicitly searches for the narrower concept.
var catalogConcepts = []catalogConcept{
	{key: "hong-kong", aliases: []string{"香港", "hk", "hong kong", "hongkong"}},
	{key: "singapore", aliases: []string{"新加坡", "狮城", "獅城", "singapore"}},
	{key: "japan", aliases: []string{"日本", "japan"}},
	{key: "taiwan", aliases: []string{"台湾", "台灣", "臺灣", "taiwan"}},
	{key: "server", aliases: []string{"服务器", "伺服器", "服務器", "server", "servers"}},
	{key: "dedicated", broader: []string{"server"}, aliases: []string{"独立服务器", "獨立伺服器", "独服", "獨服", "dedicated server", "dedicated servers", "bare metal server"}},
	{key: "vps", broader: []string{"server"}, aliases: []string{"vps", "虚拟专用服务器", "虛擬專用伺服器", "虛擬專用服務器", "virtual private server", "virtual private servers"}},
	{key: "cloud-server", broader: []string{"server"}, aliases: []string{"云服务器", "雲伺服器", "雲服務器", "云主机", "雲主機", "cloud server", "cloud servers"}},
	{key: "cloud-vps", broader: []string{"server", "cloud-server", "vps"}, aliases: []string{"云VPS", "雲VPS", "cloud vps"}},
	{key: "cdn", aliases: []string{"cdn", "内容分发", "內容分發", "内容分发网络", "內容分發網絡", "內容傳遞網路", "content delivery network"}},
	{key: "tls", aliases: []string{"ssl证书", "ssl證書", "tls证书", "tls證書", "ssl", "tls", "ssl certificate", "tls certificate"}},
	{key: "domain", aliases: []string{"域名", "網域", "domain", "domains", "domain name", "domain names"}},
	{key: "dns", aliases: []string{"dns", "域名解析", "網域解析", "domain name system"}},
	{key: "ddos", aliases: []string{"ddos", "ddos防护", "ddos防護", "ddos protection", "抗ddos"}},
	{key: "hosting", aliases: []string{"主机托管", "主機託管", "服务器托管", "伺服器託管", "colocation", "server colocation"}},
	{key: "storage", aliases: []string{"对象存储", "物件儲存", "對象存儲", "object storage"}},
	{key: "open-source", aliases: []string{"开源", "開源", "open source", "opensource"}},
	{key: "bot", aliases: []string{"机器人", "機器人", "bot", "bots"}},
	{key: "tutorial", aliases: []string{"教程", "教學", "教学", "tutorial", "tutorials"}},
	{key: "music", aliases: []string{"音乐", "音樂", "music"}},
	{key: "video", aliases: []string{"视频", "視頻", "影片", "video", "videos"}},
}

type catalogConceptAlias struct {
	text    []rune
	key     string
	broader []string
}

var catalogAliasesByInitial = func() map[rune][]catalogConceptAlias {
	index := map[rune][]catalogConceptAlias{}
	for _, concept := range catalogConcepts {
		for _, phrase := range concept.aliases {
			text := catalogKeywordRunes(phrase)
			index[text[0]] = append(index[text[0]], catalogConceptAlias{text, concept.key, concept.broader})
		}
	}
	for _, aliases := range index {
		slices.SortStableFunc(aliases, func(a, b catalogConceptAlias) int {
			return len(b.text) - len(a.text)
		})
	}
	return index
}()

type catalogKeywordToken struct {
	text    []rune
	key     string
	broader []string
}

// NFKC preserves composed spellings while folding full-width characters. A
// boundary between Han and Latin allows "香港VPS" and "香港 VPS" to tokenize alike.
func catalogKeywordRunes(value string) []rune {
	normalized := []rune(norm.NFKC.String(value))
	out := make([]rune, 0, len(normalized))
	var previous rune
	spaced := false
	for i := 0; i < len(normalized); i++ {
		c := unicode.ToLower(normalized[i])
		if !unicode.IsLetter(c) && !unicode.IsDigit(c) && !(unicode.IsMark(c) && previous != 0 && !spaced) {
			spaced = true
			continue
		}
		wordBoundary := previous == 0 || spaced || unicode.Is(unicode.Han, previous) != unicode.Is(unicode.Han, c)
		if previous != 0 && wordBoundary {
			out = append(out, ' ')
		}
		out = append(out, c)
		previous, spaced = c, false
		// Preserve punctuation that distinguishes programming languages.
		if c == 'c' && wordBoundary && i+1 < len(normalized) {
			switch {
			case normalized[i+1] == '#':
				out = append(out, '#')
				previous = '#'
				i++
			case i+2 < len(normalized) && normalized[i+1] == '+' && normalized[i+2] == '+':
				out = append(out, '+', '+')
				previous = '+'
				i += 2
			}
		}
	}
	return out
}

func catalogAliasAt(text []rune, offset int) *catalogConceptAlias {
	for _, alias := range catalogAliasesByInitial[text[offset]] {
		end := offset + len(alias.text)
		if end > len(text) || !slices.Equal(text[offset:end], alias.text) {
			continue
		}
		// Chinese compounds allow adjacent meaningful words. English aliases
		// require word boundaries, so "hk" never matches the start of a word.
		if offset > 0 && text[offset-1] != ' ' && !unicode.Is(unicode.Han, alias.text[0]) {
			continue
		}
		if end < len(text) && text[end] != ' ' && !unicode.Is(unicode.Han, alias.text[len(alias.text)-1]) {
			continue
		}
		return &alias
	}
	return nil
}

func catalogStopword(word string) bool {
	switch word {
	case "the", "of", "and", "for", "in", "to", "at", "with", "on", "or", "is", "are", "from", "by", "this", "that", "www", "http", "https":
		return true
	}
	return false
}

func catalogKeywordTokens(text []rune) []catalogKeywordToken {
	tokens := make([]catalogKeywordToken, 0, 12)
	for i := 0; i < len(text); {
		if text[i] == ' ' {
			i++
			continue
		}
		if alias := catalogAliasAt(text, i); alias != nil {
			tokens = append(tokens, catalogKeywordToken{alias.text, alias.key, alias.broader})
			i += len(alias.text)
			continue
		}
		start := i
		i++
		han := unicode.Is(unicode.Han, text[start])
		for i < len(text) && text[i] != ' ' && (!han || catalogAliasAt(text, i) == nil) {
			i++
		}
		if han || !catalogStopword(string(text[start:i])) {
			tokens = append(tokens, catalogKeywordToken{text: text[start:i]})
		}
	}
	return tokens
}

func catalogKeywordPrefixStart(word []rune) int {
	if len(word) == 0 || !unicode.Is(unicode.Latin, word[0]) {
		return catalogPrefixLimit + 1
	}
	if len(word) >= 2 && word[0] == 'c' && word[1] == '#' {
		return 2
	}
	return 3
}

func catalogKeywordTruncate(text string, maxRunes int) string {
	for offset := range text {
		if maxRunes == 0 {
			return text[:offset]
		}
		maxRunes--
	}
	return text
}

func catalogResourceSearchTerms(row Row) map[string]int {
	terms := make(map[string]int)
	title := catalogKeywordTruncate(str(row["title"]), 180)
	description := catalogKeywordTruncate(str(row["description"]), 5000)
	type keywordField struct {
		text          []rune
		tokens        []catalogKeywordToken
		weight, quota int
	}
	fields := make([]keywordField, 0, 4)
	for _, source := range []struct {
		text          string
		weight, quota int
	}{
		{title, 8, 48},
		{catalogKeywordTruncate(str(row["tags"]), 255), 9, 24},
		// Explicit hashtags remain searchable even beyond the description's
		// 500-rune prose window or after the 255-character tags column is full.
		{strings.Join(catalogMetadataHashtags(title, description), " "), 9, 16},
		{catalogKeywordTruncate(description, 500), 2, 8},
	} {
		text := catalogKeywordRunes(source.text)
		fields = append(fields, keywordField{text, catalogKeywordTokens(text), source.weight, source.quota})
	}
	set := func(term string, weight, end int) {
		if term == "" || len(term) > catalogTermByteLimit {
			return
		}
		if old, found := terms[term]; found || len(terms) < end {
			terms[term] = max(old, weight)
		}
	}
	essential := func(field keywordField, end int) {
		// Known concepts retain their exact spelling and semantic expansion.
		// Do not let a long prose token crowd these out.
		for _, token := range field.tokens {
			if token.key != "" {
				set(string(token.text), field.weight, end)
				set("~"+token.key, max(field.weight-2, 1), end)
			}
			for _, broader := range token.broader {
				set("~"+broader, max(field.weight-4, 1), end)
			}
		}
		for _, token := range field.tokens {
			if !unicode.Is(unicode.Han, token.text[0]) || len(token.text) == 1 {
				set(string(token.text), field.weight, end)
			}
		}
		// Chinese queries are matched as bigrams, so indexing only the full
		// hashtag would not make queries such as "关键词监听" searchable. Keep
		// each word together with its bigrams instead of spending the entire
		// quota on exact, unsearchable Chinese labels.
		for _, token := range field.tokens {
			if unicode.Is(unicode.Han, token.text[0]) {
				set(string(token.text), field.weight, end)
				for i := 1; i < len(token.text); i++ {
					if unicode.Is(unicode.Han, token.text[i-1]) && unicode.Is(unicode.Han, token.text[i]) {
						set(string(token.text[i-1:i+1]), field.weight, end)
					}
				}
			}
		}
		// Also preserve substring matches across adjacent concept boundaries.
		for i := 1; i < len(field.text); i++ {
			if unicode.Is(unicode.Han, field.text[i-1]) && unicode.Is(unicode.Han, field.text[i]) {
				set(string(field.text[i-1:i+1]), field.weight, end)
			}
		}
	}
	// Reserve primary terms for each source before spending the finite index
	// budget on prefixes. Duplicate terms do not consume a source's quota.
	for _, field := range fields {
		essential(field, min(len(terms)+field.quota, catalogResourceTermLimit))
	}
	// Unused quotas are shared, still preferring primary terms over expansions.
	for _, field := range fields {
		essential(field, catalogResourceTermLimit)
	}
	for _, field := range fields {
		for _, token := range field.tokens {
			for _, part := range strings.Fields(string(token.text)) {
				word := []rune(part)
				prefixStart := catalogKeywordPrefixStart(word)
				if prefixStart <= catalogPrefixLimit {
					if len(word) >= 2 && !catalogStopword(part) {
						set(part, max(field.weight-2, 1), catalogResourceTermLimit)
					}
					for n := prefixStart; n <= min(catalogPrefixLimit, len(word)-1); n++ {
						set("^"+string(word[:n]), max(field.weight-3, 1), catalogResourceTermLimit)
					}
				}
			}
		}
		// Preserve one-character Chinese qualifiers in a longer phrase, such
		// as 看 in 在线看视频. Give them less weight than literal words.
		for _, token := range field.tokens {
			if token.key == "" && len(token.text) > 1 && unicode.Is(unicode.Han, token.text[0]) {
				for _, c := range token.text {
					set(string(c), max(field.weight-4, 1), catalogResourceTermLimit)
				}
			}
		}
	}
	return terms
}

func catalogQuerySearchGroups(keyword string) [][]string {
	// Callers reject overlong queries. Retain this guard to keep the helper
	// bounded if reused by another entry point.
	if utf8.RuneCountInString(keyword) > 120 {
		return nil
	}
	groups := make([][]string, 0, catalogQueryGroupLimit)
	seen := map[string]int{}
	add := func(identity string, terms ...string) {
		if index, found := seen[identity]; found {
			for _, term := range terms {
				if !slices.Contains(groups[index], term) {
					groups[index] = append(groups[index], term)
				}
			}
			return
		}
		seen[identity] = len(groups)
		groups = append(groups, terms)
	}
	tokens := catalogKeywordTokens(catalogKeywordRunes(keyword))
	if len(tokens) == 1 && len(tokens[0].text) == 1 {
		return nil
	}
	for _, token := range tokens {
		word := string(token.text)
		switch {
		case token.key != "":
			concept := "~" + token.key
			add(concept, word, concept)
		case unicode.Is(unicode.Han, token.text[0]):
			if len(token.text) == 1 {
				add(word, word)
			}
			for i := 1; i < len(token.text); i++ {
				bigram := string(token.text[i-1 : i+1])
				add(bigram, bigram)
			}
		case len(word) > catalogTermByteLimit:
			return nil
		case len(token.text) >= catalogKeywordPrefixStart(token.text) && len(token.text) <= catalogPrefixLimit:
			add(word, word, "^"+word)
		default:
			add(word, word)
		}
		if len(groups) > catalogQueryGroupLimit {
			return nil
		}
	}
	return groups
}

// A location + one known resource concept is a useful broad query. Keep the
// full intersection as the strongest match, but allow the resource concept on
// its own as a lower-ranked fallback (for example, "香港服务器" also finds
// resources tagged only "服务器"). Unknown qualifiers deliberately disable
// broadening, so "香港安全CDN" still requires all three concepts.
func catalogQueryBroadeningGroup(keyword string) int {
	tokens := catalogKeywordTokens(catalogKeywordRunes(keyword))
	if len(tokens) < 2 {
		return -1
	}

	hasLocation := false
	category := ""
	for _, token := range tokens {
		if token.key == "" {
			return -1
		}
		switch token.key {
		case "hong-kong", "singapore", "japan", "taiwan":
			hasLocation = true
		default:
			if category != "" && category != token.key {
				return -1
			}
			category = token.key
		}
	}
	if !hasLocation || category == "" {
		return -1
	}

	for i, group := range catalogQuerySearchGroups(keyword) {
		if slices.Contains(group, "~"+category) {
			return i
		}
	}
	return -1
}
