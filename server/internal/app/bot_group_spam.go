package app

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var groupSpamDestinationPattern = regexp.MustCompile(`(?i)(?:https?://|tg://|www\.|t\.me/|telegram\.me/)[^\s<>]+|@[a-z0-9_]{5,32}\b`)

// Rules use multiple signals; an isolated word such as "账号" or "红包", a
// telephone number, or a normal reply is not sufficient evidence of spam.
var groupSpamOffers = []string{
	"源头批发", "账号批发", "批发供应", "批发", "出售", "现货", "低价", "价格实惠",
	"全网最低", "自助下单", "自动发卡", "自助发卡", "快递面交", "面交", "招代理",
	"代充", "代刷", "接单", "招跑分", "招车队", "招码商", "招募长期合作",
	"商城模式跑分", "实力总代", "可接定制", "定制外型",
}
var groupSpamCallsToAction = []string{
	"咨询联系", "联系客服", "欢迎咨询", "咨询客服", "联系我", "私聊", "私信",
	"加我", "加群", "点击领取", "立即领取", "领取红包", "马上下单", "自助下单", "自助发卡",
	"自助操作", "赶快行动", "需要请点击", "点击链接", "官方网站", "联系方式", "欢迎验证",
}
var groupSpamRiskSubjects = []string{
	"洗口令", "洗钱", "洗资", "洗資", "假币", "假幣", "跑分", "刷粉", "刷赞",
	"刷讚", "涨粉", "賣號", "卖号", "买号", "買號", "出售账号", "账号批发",
	"迷药", "春药", "聽話水", "听话水", "针孔摄像头", "针孔攝像頭",
}

func groupSpamNormalize(text string) string {
	// Full-width letters and invisible formatting are commonly used to evade
	// exact keyword checks. Do not change the message saved or displayed.
	return strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, norm.NFKC.String(text)))
}

func groupSpamContains(text string, words []string) bool {
	for _, word := range words {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

// Inspect only fields authored in this message. reply_to_message and
// external_reply are deliberately kept separate to avoid blaming a reporter
// for the spam they are replying to. No recursive traversal or network lookup.
func groupSpamText(message Row) string {
	parts := []string{str(message["text"]), str(message["caption"])}
	contact := object(message["contact"])
	parts = append(parts, str(contact["first_name"]), str(contact["last_name"]), str(contact["vcard"]))
	checklist := object(message["checklist"])
	parts = append(parts, str(checklist["title"]))
	for i, task := range rowsOf(checklist["tasks"]) {
		if i >= 100 {
			break
		}
		parts = append(parts, str(task["text"]))
	}
	for _, line := range rowsOfRows(object(message["reply_markup"])["inline_keyboard"]) {
		for _, button := range line {
			parts = append(parts, str(button["text"]), str(button["url"]),
				str(object(button["login_url"])["url"]), str(object(button["web_app"])["url"]))
		}
	}
	for _, key := range []string{"entities", "caption_entities"} {
		for _, entity := range rowsOf(message[key]) {
			if str(entity["type"]) == "text_link" {
				parts = append(parts, str(entity["url"]))
			}
		}
	}
	return groupSpamNormalize(strings.Join(parts, "\n"))
}

func groupSpamHasDestination(message Row) bool {
	if len(object(message["contact"])) > 0 || groupMessageHasLinkButtons(message) ||
		groupSpamDestinationPattern.MatchString(groupSpamText(message)) {
		return true
	}
	entitySets := []any{message["entities"], message["caption_entities"]}
	checklist := object(message["checklist"])
	entitySets = append(entitySets, checklist["title_entities"])
	for i, task := range rowsOf(checklist["tasks"]) {
		if i >= 100 {
			break
		}
		entitySets = append(entitySets, task["text_entities"])
	}
	for _, set := range entitySets {
		for _, entity := range rowsOf(set) {
			switch str(entity["type"]) {
			case "mention", "text_mention", "url", "text_link", "phone_number", "email":
				return true
			}
		}
	}
	return false
}

func groupSpamExternalReply(message Row) bool {
	external := object(message["external_reply"])
	if len(external) == 0 {
		return false
	}
	chatID := integer(object(message["chat"])["id"])
	// Telegram also uses external_reply for another topic in the same group.
	// The strict cross-chat setting must not block those local discussions.
	if sourceID := integer(object(external["chat"])["id"]); sourceID != 0 {
		return sourceID != chatID
	}
	origin := object(external["origin"])
	for _, key := range []string{"chat", "sender_chat"} {
		if sourceID := integer(object(origin[key])["id"]); sourceID != 0 {
			return sourceID != chatID
		}
	}
	return true
}

func groupSpamQuotedText(message Row) string {
	external := object(message["external_reply"])
	origin := object(external["origin"])
	return groupSpamNormalize(strings.Join([]string{
		str(object(message["quote"])["text"]),
		groupSpamText(object(message["reply_to_message"])),
		groupSpamText(external),
		str(object(external["chat"])["title"]),
		str(object(origin["chat"])["title"]),
		str(object(origin["sender_chat"])["title"]),
	}, "\n"))
}

func groupSpamDiscussion(text string) bool {
	return groupSpamContains(text, []string{"举报", "诈骗", "騙子", "骗子", "不要", "别信", "勿信", "警惕", "小心", "垃圾", "删除", "骗人", "骗局", "反诈"})
}

func groupSpamDestinations(text string) map[string]bool {
	// Keep token boundaries and the complete URL (including path and query).
	// Flattening whitespace first could merge neighboring usernames or URLs.
	text = norm.NFKC.String(text)
	destinations := map[string]bool{}
	for _, match := range groupSpamDestinationPattern.FindAllStringIndex(text, -1) {
		if match[0] > 0 {
			previous, _ := utf8.DecodeLastRuneInString(text[:match[0]])
			if unicode.IsLetter(previous) || unicode.IsNumber(previous) || previous == '_' || previous == '@' {
				continue // An email suffix or embedded string is not a standalone entry.
			}
		}
		destination := text[match[0]:match[1]]
		if strings.HasPrefix(destination, "@") {
			destination = strings.ToLower(destination)
		}
		destinations[destination] = true
	}
	return destinations
}

func groupSpamLocalQuoteDestination(message Row, body string) bool {
	reply := object(message["reply_to_message"])
	if len(reply) == 0 {
		return false
	}
	if sourceID := integer(object(reply["chat"])["id"]); sourceID != 0 && sourceID != integer(object(message["chat"])["id"]) {
		return false
	}
	// Only explicit text in the direct reply/quote is evidence. Do not infer an
	// ad destination from the original sender's username or an older reply.
	quoted := strings.Join([]string{str(reply["text"]), str(reply["caption"]), str(object(message["quote"])["text"])}, "\n")
	known := groupSpamDestinations(quoted)
	current := groupSpamDestinations(body)
	if len(current) == 0 {
		return false
	}
	for destination := range current {
		if !known[destination] {
			return false
		}
	}
	return true
}

// A bare contact destination beneath an advertising quote is an ad delivery
// pattern. A normal sentence reporting or discussing that quote is not.
func groupSpamQuotePromotion(message Row, ownText string) bool {
	if !groupSpamHasDestination(message) {
		return false
	}
	if groupSpamDiscussion(ownText) {
		return false
	}
	if groupSpamContains(ownText, groupSpamCallsToAction) {
		return true
	}
	// Use original whitespace to keep separate usernames/URLs separate.
	body := strings.TrimSpace(str(message["text"]) + " " + str(message["caption"]))
	withoutDestinations := groupSpamDestinationPattern.ReplaceAllString(norm.NFKC.String(body), "")
	for _, r := range withoutDestinations {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return false
		}
	}
	// Mentioning a moderator in a group reply is not endorsement of an ad.
	// Every current local bare entry must occur as a complete quoted entry.
	return body != "" && (groupSpamExternalReply(message) || groupSpamLocalQuoteDestination(message, body))
}

func groupSpamKeyword(text string, group Row) string {
	for _, keyword := range strings.Split(str(group["spam_keywords"]), "\n") {
		normalized := groupSpamNormalize(keyword)
		if normalized != "" && strings.Contains(text, normalized) {
			return "垃圾关键词：" + clip(strings.TrimSpace(keyword), 60)
		}
	}
	return ""
}

func groupSpamReason(message, group Row) string {
	if !boolean(group["spam_enabled"]) {
		return ""
	}
	contact := len(object(message["contact"])) > 0
	checklist := len(object(message["checklist"])) > 0
	if contact && boolean(group["spam_block_contacts"]) {
		return "严格规则：联系人名片"
	}
	if checklist && boolean(group["spam_block_checklists"]) {
		return "严格规则：任务清单"
	}
	if boolean(group["spam_block_external_replies"]) && groupSpamExternalReply(message) {
		return "严格规则：外部引用"
	}
	text := groupSpamText(message)
	if reason := groupSpamKeyword(text, group); reason != "" {
		return reason
	}
	// Explicit keyword/strict policies remain authoritative. The built-in
	// heuristic stays conservative about members discussing or reporting ads.
	if groupSpamDiscussion(text) {
		return ""
	}
	offer := groupSpamContains(text, groupSpamOffers)
	action := groupSpamContains(text, groupSpamCallsToAction)
	risk := groupSpamContains(text, groupSpamRiskSubjects)
	destination := groupSpamHasDestination(message)
	// Contacts supply their own destination; checklists still need concrete
	// promotional language, not merely several tasks or account-related words.
	// Certain explicit high-risk products (for example, drugs or covert
	// cameras) are often advertised without the usual "low price/sale" words.
	// Require a second commercial signal for those too; an isolated mention in
	// a warning or discussion must not be enough to delete a message.
	if risk && (offer || action && destination) || offer && action && destination {
		if contact {
			return "垃圾信息：联系人广告"
		}
		if checklist {
			return "垃圾信息：任务清单营销"
		}
		if destination {
			return "垃圾信息：推广引流"
		}
	}
	if groupSpamQuotePromotion(message, text) {
		quoted := groupSpamQuotedText(message)
		if reason := groupSpamKeyword(quoted, group); reason != "" {
			return "引用引流：" + reason
		}
		quotedOffer := groupSpamContains(quoted, groupSpamOffers)
		quotedAction := groupSpamContains(quoted, groupSpamCallsToAction)
		if groupSpamContains(quoted, groupSpamRiskSubjects) && (quotedOffer || quotedAction) ||
			quotedOffer && quotedAction {
			return "垃圾信息：引用引流广告"
		}
	}
	return ""
}
