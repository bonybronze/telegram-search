package app

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

var telegramPageStat = regexp.MustCompile(`^([0-9]+(?:[,. ][0-9]+)*(?: ?[kmb])?) (members?|subscribers?|monthly users?)(?:,|$)`)
var telegramExactCount = regexp.MustCompile(`^(?:[0-9]+|[0-9]{1,3}(?:,[0-9]{3})+|[0-9]{1,3}(?: [0-9]{3})+)$`)

func telegramDetectedType(kind string) bool {
	switch kind {
	case "bot", "group", "channel", "video", "audio", "file", "article":
		return true
	default:
		return false
	}
}

func telegramMetadataStat(extra string) (label string, count int64) {
	// Preview pages may separate digits and words with non-breaking spaces.
	match := telegramPageStat.FindStringSubmatch(strings.ToLower(strings.Join(strings.Fields(extra), " ")))
	if match == nil {
		return "", 0
	}
	label = match[2]
	if strings.HasPrefix(label, "monthly user") {
		// Monthly bot users are not group members or channel subscribers.
		return label, 0
	}
	if !telegramExactCount.MatchString(match[1]) {
		// The label still establishes the type without establishing an exact count.
		return label, 0
	}
	digits := strings.ReplaceAll(strings.ReplaceAll(match[1], ",", ""), " ", "")
	count, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return label, 0
	}
	return label, count
}

func telegramMetadataTitleFallback(title, path string) bool {
	title = strings.ToLower(strings.TrimSpace(title))
	switch title {
	case "", "telegram", "telegram contact", "telegram: join group chat", "telegram: join channel",
		strings.ToLower(path), "@" + strings.ToLower(path), "https://t.me/" + strings.ToLower(path), "t.me/" + strings.ToLower(path):
		return true
	}
	return strings.HasPrefix(title, "telegram: contact @") || strings.HasPrefix(title, "telegram: view @")
}

func nodeAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}
func nodeClass(n *html.Node, class string) bool {
	for _, s := range strings.Fields(nodeAttr(n, "class")) {
		if s == class {
			return true
		}
	}
	return false
}
func findNode(n *html.Node, predicate func(*html.Node) bool) *html.Node {
	if predicate(n) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findNode(c, predicate); found != nil {
			return found
		}
	}
	return nil
}
func classNode(n *html.Node, class string) *html.Node {
	if n == nil {
		return nil
	}
	return findNode(n, func(n *html.Node) bool { return nodeClass(n, class) })
}
func nodeText(n *html.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		if n.Data == "br" {
			b.WriteString(" ")
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

func telegramProfileKind(doc *html.Node, linkPath string, invite bool) (string, int64) {
	// The published page statistics are authoritative; don't infer bot
	// identity from the username ending, title, or user-written description.
	kind, members := "other", int64(0)
	findNode(doc, func(n *html.Node) bool {
		if !nodeClass(n, "tgme_page_extra") {
			return false
		}
		label, count := telegramMetadataStat(nodeText(n))
		switch {
		case strings.HasPrefix(label, "member"):
			kind, members = "group", count
		case strings.HasPrefix(label, "subscriber"):
			kind, members = "channel", count
		case !invite && strings.HasPrefix(label, "monthly user"):
			kind = "bot"
			return false
		default:
			return false
		}
		return true
	})
	if kind != "other" {
		return kind, members
	}

	action := classNode(doc, "tgme_page_action")
	if action == nil {
		return "other", 0
	}
	findNode(action, func(n *html.Node) bool {
		if n.Type != html.ElementNode || n.Data != "a" {
			return false
		}
		target, err := url.Parse(nodeAttr(n, "href"))
		if err != nil || target.Scheme != "tg" || target.User != nil {
			return false
		}
		label := strings.ToLower(nodeText(n))
		params := target.Query()
		if invite {
			if target.Host != "join" || params.Get("invite") != strings.TrimPrefix(linkPath, "+") {
				return false
			}
			switch label {
			case "join group", "join group chat":
				kind = "group"
			case "join channel":
				kind = "channel"
			}
		} else if target.Host == "resolve" && strings.EqualFold(params.Get("domain"), linkPath) &&
			(label == "start bot" || nodeClass(n, "tgme_action_bot")) {
			kind = "bot"
		}
		return kind != "other"
	})
	return kind, 0
}

func parseTelegramMetadata(body, link string) (Row, error) {
	doc, e := html.Parse(strings.NewReader(body))
	if e != nil {
		return nil, e
	}
	u, e := url.Parse(link)
	if e != nil {
		return nil, e
	}
	path := strings.Trim(u.Path, "/")
	title, desc, kind := "", "", "other"
	titleFallback := false
	unverifiedMedia := false
	var members int64
	bad := func() (Row, error) {
		return nil, &DomainError{Status: 422, Message: "无法获取该链接的公开标题，请确认链接有效且内容可公开访问。"}
	}
	_, invite := telegramInviteURL(link)
	if !invite && strings.Contains(path, "/") {
		n := findNode(doc, func(n *html.Node) bool {
			return nodeClass(n, "tgme_widget_message") && strings.EqualFold(nodeAttr(n, "data-post"), path)
		})
		if n == nil || classNode(n, "tgme_widget_message_error") != nil {
			return bad()
		}
		desc = nodeText(classNode(n, "tgme_widget_message_text"))
		unverifiedMedia = classNode(n, "message_media_not_supported") != nil ||
			classNode(n, "tgme_widget_message_media_not_supported") != nil
		switch {
		case classNode(n, "tgme_widget_message_video_player") != nil:
			kind = "video"
		case classNode(n, "tgme_widget_message_audio") != nil:
			kind = "audio"
		case classNode(n, "tgme_widget_message_document") != nil:
			kind = "file"
		case classNode(n, "tgme_widget_message_photo_wrap") != nil:
			kind = "article"
		case desc != "":
			kind = "article"
		default:
			return bad()
		}
		for _, class := range []string{"tgme_widget_message_document_title", "tgme_widget_message_audio_title", "tgme_widget_message_text", "tgme_widget_message_owner_name"} {
			if title = nodeText(classNode(n, class)); title != "" {
				titleFallback = class == "tgme_widget_message_owner_name"
				break
			}
		}
	} else {
		n := classNode(doc, "tgme_page_title")
		if n == nil {
			return bad()
		}
		title = nodeText(n)
		meta := findNode(doc, func(n *html.Node) bool { return n.Data == "meta" && nodeAttr(n, "property") == "og:title" })
		if meta != nil {
			ogTitle := nodeAttr(meta, "content")
			if ogTitle != "" && (telegramMetadataTitleFallback(title, path) || !telegramMetadataTitleFallback(ogTitle, path)) {
				title = ogTitle
			}
		}
		titleFallback = telegramMetadataTitleFallback(title, path)
		desc = nodeText(classNode(doc, "tgme_page_description"))
		kind, members = telegramProfileKind(doc, path, invite)
	}
	if strings.TrimSpace(title) == "" {
		return bad()
	}
	data := Row{"title": clip(title, 180), "description": clip(desc, 5000), "type": kind, "url": link}
	if titleFallback {
		data["title_fallback"] = true
	}
	if unverifiedMedia {
		data["unverified_media"] = true
	}
	if members > 0 {
		data["members"] = members
	}
	return data, nil
}
func (a *App) submitTelegram(ctx context.Context, userID int64, raw string) (Row, error) {
	// This entry point is used by the bot's private /add flow. It has no
	// per-hour submission quota, but still applies account, duplicate,
	// metadata validation and approval checks below.
	return a.submitTelegramFields(ctx, userID, Row{"url": raw}, false)
}

func (a *App) submitWebCatalog(ctx context.Context, userID int64, input Row) (Row, error) {
	switch kind := str(input["type"]); kind {
	case "", "auto", "group", "channel":
		return a.submitTelegramWithFields(ctx, userID, input)
	default:
		if telegramDetectedType(kind) && str(a.Settings()[settingSubmissionsAutoApprove]) == "1" {
			return a.submitTelegramWithFields(ctx, userID, input)
		}
		return a.catalogSubmit(ctx, userID, input, 0)
	}
}

func (a *App) submitTelegramWithFields(ctx context.Context, userID int64, input Row) (Row, error) {
	return a.submitTelegramFields(ctx, userID, input, true)
}

func (a *App) submitTelegramFields(ctx context.Context, userID int64, input Row, enforceQuota bool) (Row, error) {
	kind := str(input["type"])
	manual := kind != "" && kind != "auto"
	linkType := "other"
	if manual {
		linkType = kind
	}
	link, e := NormalizeResourceURL(str(input["url"]), linkType)
	if e != nil {
		return nil, e
	}
	title, e := catalogText(input["title"], 180, false)
	if e != nil {
		return nil, e
	}
	description, e := catalogText(input["description"], 5000, false)
	if e != nil {
		return nil, e
	}
	settings := a.Settings()
	if str(settings["submissions_enabled"]) != "1" {
		return nil, catalogErr(403, "暂未开放资源提交，请稍后再来。")
	}
	_, invite := telegramInviteURL(link)
	if !invite && manual && !telegramCountedChat(kind) && str(settings[settingSubmissionsAutoApprove]) != "1" {
		return a.Submit(userID, input)
	}
	u, e := one(a.DB, "SELECT * FROM ts_users WHERE id=?", userID)
	if e != nil {
		return nil, e
	}
	if u == nil || !boolean(u["status"]) {
		return nil, &DomainError{Status: 403, Message: "当前账号已停用。"}
	}
	if !boolean(u["submission_allowed"]) {
		return nil, &DomainError{Status: 403, Message: "你已被禁止提交收录。" + str(u["submission_note"])}
	}
	for _, table := range []string{"resources", "submissions"} {
		r, e := one(a.DB, "SELECT * FROM ts_"+table+" WHERE url_hash=?", hash(link))
		if e != nil {
			return nil, e
		}
		if r != nil {
			return nil, &DomainError{Status: 409, Message: catalogDuplicateMessage(r, table == "submissions")}
		}
	}
	// Website submissions retain their existing quota. Private bot /add
	// submissions do not consume or depend on that shared website bucket.
	if enforceQuota {
		if e = a.limitCatalogSubmission(userID); e != nil {
			return nil, e
		}
	}
	meta, e := a.fetchTelegramMetadata(ctx, link)
	if invite {
		// Only publish Telegram's metadata, even for manually filled web forms.
		// Some private chats have no accessible preview at all.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if e != nil {
			meta = Row{"title": "Telegram 私人邀请", "type": "other", "url": link}
		}
		meta["category_id"] = input["category_id"]
		return a.persistCatalogSubmissionContext(ctx, userID, meta, 0, true, telegramChatMembers(str(meta["type"]), meta))
	}
	eligible := e == nil &&
		telegramDetectedType(str(meta["type"])) && !boolean(meta["title_fallback"]) && !boolean(meta["unverified_media"]) &&
		(!manual || str(meta["type"]) == kind) &&
		(title == "" || title == str(meta["title"])) && (description == "" || description == str(meta["description"]))
	if e != nil {
		if ctx.Err() != nil {
			return nil, e
		}
		switch {
		case manual:
			return a.persistCatalogSubmissionContext(ctx, userID, input, 0, false, 0)
		case title != "":
			// The web form can provide a title even when Telegram can't
			// confirm the type. Allow an administrator to review it.
			meta = Row{"type": "other", "url": link}
		default:
			return nil, e
		}
	}
	if manual && (!eligible || str(settings[settingSubmissionsAutoApprove]) != "1") {
		return a.persistCatalogSubmissionContext(ctx, userID, input, 0, false, telegramChatMembers(kind, meta))
	}
	if title != "" {
		meta["title"] = title
	}
	if description != "" {
		meta["description"] = description
	}
	meta["category_id"] = input["category_id"]
	return a.persistCatalogSubmissionContext(ctx, userID, meta, 0, eligible, telegramChatMembers(str(meta["type"]), meta))
}

func telegramCountedChat(kind string) bool {
	return kind == "group" || kind == "channel"
}

func telegramChatMembers(kind string, preview Row) int64 {
	if !telegramCountedChat(kind) || kind != str(preview["type"]) {
		return 0
	}
	return max(0, integer(preview["members"]))
}

// Admin creation is best-effort: a missing public count must not prevent
// saving a valid resource, and no network request is made inside a write lock.
func (a *App) previewTelegramChatMembers(ctx context.Context, rawURL, kind string) int64 {
	if kind == "" {
		kind = "channel" // Default for direct resource creation.
	}
	if !telegramCountedChat(kind) {
		return 0
	}
	link, err := NormalizeResourceURL(rawURL, kind)
	if err != nil || strings.Count(strings.TrimPrefix(link, "https://t.me"), "/") != 1 {
		return 0
	}
	preview, err := a.fetchTelegramMetadata(ctx, link)
	if err != nil {
		return 0
	}
	return telegramChatMembers(kind, preview)
}

func (a *App) fetchTelegramMetadata(ctx context.Context, link string) (Row, error) {
	preview := link
	if strings.Count(strings.TrimPrefix(link, "https://t.me"), "/") == 2 {
		preview += "?embed=1&mode=tme"
	}
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	if a.HTTP != nil {
		client.Transport = a.HTTP.Transport
	}
	req, e := http.NewRequestWithContext(ctx, "GET", preview, nil)
	if e != nil {
		return nil, e
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 StarIndex/1.0")
	req.Header.Set("Accept-Language", "en")
	res, e := client.Do(req)
	if e != nil {
		return nil, &DomainError{Status: 503, Message: "暂时无法获取链接标题，请稍后重新发送。"}
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, &DomainError{Status: 422, Message: "链接没有可访问的公开页面。"}
	}
	b, e := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if e != nil {
		return nil, e
	}
	return parseTelegramMetadata(string(b), link)
}
