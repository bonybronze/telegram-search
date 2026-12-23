package app

import (
	"strings"
	"testing"
)

func TestGroupSpamScreenshotPatterns(t *testing.T) {
	// Synthetic examples model message structure, not screenshot identities.
	group := Row{"spam_enabled": 1}
	for _, tc := range []struct {
		name    string
		message Row
		reason  string
	}{
		{"external_quote", Row{
			"text":           "@sample_agent",
			"external_reply": Row{"origin": Row{"type": "channel", "chat": Row{"title": "红包洗口令"}}},
			"quote":          Row{"text": "新模式洗口令，自助操作即可"},
		}, "引用引流"},
		{"contact", Row{"contact": Row{"phone_number": "+1 202 555 0100", "first_name": "假币洗钱交流群", "last_name": "快递面交都可"}}, "联系人广告"},
		{"checklist", Row{"checklist": Row{"title": "源头批发供应海外社媒账号", "tasks": []Row{
			{"text": "海外社媒刷粉刷赞"},
			{"text": "咨询联系 @sample_agent"},
			{"text": "价格实惠，自助发卡"},
		}}}, "任务清单营销"},
		{"caption", Row{"caption": "低价出售账号，咨询联系 @sample_agent"}, "推广引流"},
		{"hidden_link", Row{"text": "低价账号，欢迎咨询", "entities": []Row{{"type": "text_link", "url": "https://example.org/sales"}}}, "推广引流"},
		{"checklist_hidden_link", Row{"checklist": Row{"title": "低价自助下单", "tasks": []Row{{"text": "点击购买", "text_entities": []Row{{"type": "text_link", "url": "https://example.org/sales"}}}}}}, "任务清单营销"},
		{"button", Row{"text": "低价账号", "reply_markup": Row{"inline_keyboard": [][]Row{{{"text": "咨询联系", "url": "https://example.org/sales"}}}}}, "推广引流"},
		{"illicit_product_ad", Row{"text": "专业迷药-春药-听话水-针孔摄像头\n可接任何定制外型\n需要请点击链接 https://t.me/example_sales"}, "推广引流"},
		{"money_mule_recruitment", Row{"text": "招跑分 招车队 招码商 商城模式跑分，招募长期合作。无需押金，红利实时结算，实力总代线路欢迎验证。联系方式 @sample_agent 官网 sample.example.com"}, "推广引流"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, message := range []Row{tc.message, decode(encode(tc.message))} {
				reason := groupSpamReason(message, group)
				if !strings.Contains(reason, tc.reason) {
					t.Fatalf("reason = %q, want %q", reason, tc.reason)
				}
				if groupMessageReason(message, group) != reason {
					t.Fatal("spam rule not connected to message moderation")
				}
				if groupSpamReason(message, Row{}) != "" {
					t.Fatal("default-disabled rule matched content")
				}
			}
		})
	}
}

func TestGroupSpamPreservesOrdinaryDiscussion(t *testing.T) {
	group := Row{"spam_enabled": 1}
	ad := Row{"text": "低价出售账号，咨询联系 @sample_agent"}
	for name, message := range map[string]Row{
		"keyword_search": {"text": "服务器"},
		"ordinary_link":  {"text": "项目文档 https://example.org/docs"},
		"contact":        {"contact": Row{"phone_number": "+1 202 555 0100", "first_name": "小林", "last_name": "同学"}},
		"checklist":      {"checklist": Row{"title": "开发检查", "tasks": []Row{{"text": "修复账号登录"}, {"text": "更新文档"}}}},
		"quoted_report":  {"text": "请管理员删除这条垃圾广告 @sample_admin", "reply_to_message": ad},
		"body_report":    {"text": "请不要私聊这个出售账号的骗子 @sample_agent"},
		"local_mention":  {"text": "@sample_admin", "reply_to_message": ad},
		"quoted_question": {
			"text": "这是不是诈骗？ @sample_admin", "external_reply": Row{"origin": Row{"type": "channel"}},
			"quote": Row{"text": "低价出售账号，咨询联系 @sample_agent"},
		},
		"bare_risk_discussion": {"text": "@sample_admin", "quote": Row{"text": "请警惕洗钱犯罪"}},
		"drug_warning":         {"text": "警方提醒：勿信迷药广告，遇到请举报。"},
		"quoted_only":          {"text": "谢谢提醒", "quote": Row{"text": "低价出售账号，咨询联系 @sample_agent"}},
		"normal_external":      {"text": "这个方案不错", "external_reply": Row{"origin": Row{"type": "channel"}}},
		"account_discussion":   {"text": "我的账号登录不上，请教如何解决"},
		"红包":                   {"text": "谢谢大家的红包"},
		"ordinary_mention":     {"text": "@sample_friend"},
		"sender_name":          {"text": "服务器", "from": Row{"first_name": "低价账号批发，咨询联系", "username": "sample_agent"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := groupSpamReason(message, group); got != "" {
				t.Fatal("ordinary content misclassified:", got)
			}
		})
	}
}

func TestGroupSpamLocalQuoteMatchesOnlyCompleteDestinations(t *testing.T) {
	group := Row{"spam_enabled": 1}
	for _, tc := range []struct {
		name, body, quoted string
		want               bool
	}{
		{"same_username", "@sample_agent", "低价出售账号，咨询联系 @sample_agent", true},
		{"username_case", "@SAMPLE_AGENT", "低价出售账号，咨询联系 @sample_agent", true},
		{"same_full_url", "https://example.org/sales?item=1", "低价出售账号，咨询联系 https://example.org/sales?item=1", true},
		{"different_moderator", "@sample_admin", "低价出售账号，咨询联系 @sample_agent", false},
		{"username_prefix", "@sample_agent", "低价出售账号，咨询联系 @sample_agent_other", false},
		{"username_suffix", "@sample_agent", "低价出售账号，咨询联系 @other_sample_agent", false},
		{"email_suffix", "@sample_agent", "低价出售账号，咨询联系 person@sample_agent", false},
		{"url_path_prefix", "https://example.org/sales", "低价出售账号，咨询联系 https://example.org/sales/other", false},
		{"url_query_difference", "https://example.org/sales?item=1", "低价出售账号，咨询联系 https://example.org/sales?item=10", false},
		{"url_case_difference", "https://example.org/Sales", "低价出售账号，咨询联系 https://example.org/sales", false},
		{"multiple_entries_one_unknown", "@sample_agent @sample_admin", "低价出售账号，咨询联系 @sample_agent", false},
		{"report_same_entry", "请举报这个骗子 @sample_agent", "低价出售账号，咨询联系 @sample_agent", false},
		{"ordinary_quote_same_entry", "@sample_agent", "请看开发文档，作者 @sample_agent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, field := range []string{"text", "caption", "quote"} {
				reply := Row{"message_id": 101, "chat": Row{"id": -10}}
				message := Row{"chat": Row{"id": -10}, "text": tc.body, "reply_to_message": reply}
				if field == "quote" {
					message["quote"] = Row{"text": tc.quoted}
				} else {
					reply[field] = tc.quoted
				}
				if reason := groupSpamReason(decode(encode(message)), group); (reason != "") != tc.want {
					t.Fatalf("%s reason = %q, want blocked %t", field, reason, tc.want)
				}
			}
		})
	}
	for name, reply := range map[string]Row{
		"author_only": {"text": "低价出售账号，欢迎咨询", "from": Row{"username": "sample_agent"}},
		"older_reply": {"text": "低价出售账号，欢迎咨询", "reply_to_message": Row{"text": "咨询联系 @sample_agent"}},
		"other_chat":  {"text": "低价出售账号，咨询联系 @sample_agent", "chat": Row{"id": -20}},
	} {
		t.Run(name, func(t *testing.T) {
			if reason := groupSpamReason(Row{"chat": Row{"id": -10}, "text": "@sample_agent", "reply_to_message": reply}, group); reason != "" {
				t.Fatal("local destination inferred from unsupported source", reason)
			}
		})
	}
}

func TestGroupSpamKeywordCoverageAndAttribution(t *testing.T) {
	group := Row{"spam_enabled": 1, "spam_keywords": "专属推广\nbatchsale"}
	for name, message := range map[string]Row{
		"text":          {"text": "专\u200b属 推广"},
		"caption":       {"caption": "专属推广"},
		"contact_name":  {"contact": Row{"first_name": "专属推广"}},
		"contact_vcard": {"contact": Row{"first_name": "名片", "vcard": "NOTE:专属推广"}},
		"check_title":   {"checklist": Row{"title": "专属推广"}},
		"check_task":    {"checklist": Row{"title": "清单", "tasks": []Row{{"text": "专属推广"}}}},
		"case_width":    {"text": "ＢＡＴＣＨＳＡＬＥ"},
		"button":        {"reply_markup": Row{"inline_keyboard": [][]Row{{{"text": "专属推广", "callback_data": "anything"}}}}},
		"hidden_url":    {"text": "这里", "entities": []Row{{"type": "text_link", "url": "https://example.org/batchsale"}}},
		"quote_lead":    {"text": "@sample_agent", "quote": Row{"text": "专属推广"}, "external_reply": Row{"origin": Row{"type": "channel"}}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := groupSpamReason(decode(encode(message)), group); !strings.Contains(got, "垃圾关键词") {
				t.Fatal("configured keyword missed:", got)
			}
		})
	}
	for _, message := range []Row{
		{"text": "请删除垃圾信息 @sample_admin", "quote": Row{"text": "专属推广"}},
		{"text": "这个是垃圾信息吗", "reply_to_message": Row{"text": "专属推广"}},
		{"text": "@sample_admin", "reply_to_message": Row{"text": "普通消息", "reply_to_message": Row{"text": "专属推广"}}},
		{"text": "你好", "from": Row{"first_name": "专属推广"}},
	} {
		if reason := groupSpamReason(message, group); reason != "" {
			t.Fatal("attributed someone else's content to the sender", reason)
		}
	}
}

func TestGroupSpamStrictSwitches(t *testing.T) {
	for _, tc := range []struct {
		key     string
		message Row
	}{
		{"spam_block_contacts", Row{"contact": Row{"first_name": "联系人"}}},
		{"spam_block_checklists", Row{"checklist": Row{"title": "每日事项"}}},
		{"spam_block_external_replies", Row{"chat": Row{"id": -10}, "external_reply": Row{"chat": Row{"id": -20}}}},
	} {
		if groupSpamReason(tc.message, Row{tc.key: 1}) != "" {
			t.Fatal("child setting enabled moderation without master", tc.key)
		}
		if groupContentModerationEnabled(Row{tc.key: 1}) {
			t.Fatal("child setting requires deletion capability while inactive", tc.key)
		}
		if got := groupSpamReason(tc.message, Row{"spam_enabled": 1, tc.key: 1}); !strings.Contains(got, "严格规则") {
			t.Fatal("strict setting did not block", tc.key, got)
		}
	}
	group := Row{"spam_enabled": 1, "spam_block_external_replies": 1}
	for _, m := range []Row{
		{"chat": Row{"id": -10}, "reply_to_message": Row{"message_id": 42, "chat": Row{"id": -10}}},
		{"chat": Row{"id": -10}, "external_reply": Row{"chat": Row{"id": -10}}},
		{"chat": Row{"id": -10}, "external_reply": Row{"origin": Row{"type": "chat", "sender_chat": Row{"id": -10}}}},
	} {
		if got := groupSpamReason(m, group); got != "" {
			t.Fatal("same-group topic reply treated as external", got)
		}
	}
	if !groupContentModerationEnabled(Row{"spam_enabled": 1}) {
		t.Fatal("master switch did not activate content moderation")
	}
}
