package main

import (
	"regexp"
	"slices"
	"strings"
)

type incoming struct {
	Chat, Sender, ID, Text string
	Group                  bool
	Mentions               []string
	Quote                  *quote
}

type quote struct {
	ID     string `json:"message_id"`
	Sender string `json:"sender_id"`
	Text   string `json:"text"`
}

type payload struct {
	ChatType         string   `json:"chat_type"`
	ChatID           string   `json:"chat_id"`
	SenderID         string   `json:"sender_id"`
	MessageID        string   `json:"message_id"`
	Text             string   `json:"text"`
	BotMentioned     bool     `json:"is_bot_mentioned"`
	MentionedBotIDs  []string `json:"mentioned_bot_ids"`
	Quote            *quote   `json:"reply"`
	ResponseMentions []string `json:"response_mentions"`
}

var redactions = []struct {
	pattern *regexp.Regexp
	value   string
}{
	{regexp.MustCompile(`(?i)https?://(?:localhost|127\.0\.0\.1|0\.0\.0\.0|10\.|192\.168\.|172\.(?:1[6-9]|2\d|3[01])\.)[^\s]*`), "[REDACTED_PRIVATE_URL]"},
	{regexp.MustCompile(`(?i)(token|secret|api[_ -]?key|password|passwd)\s*[:=]\s*[^\s,;]+`), "${1}=[REDACTED_SECRET]"},
	{regexp.MustCompile(`(?i)\b[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,}\b`), "[REDACTED_EMAIL]"},
	{regexp.MustCompile(`(?i)\b(nik|ktp)(\s*[:#]?\s*)\d{16}\b`), "${1}${2}[REDACTED_NIK]"},
	{regexp.MustCompile(`\b\d{16}\b`), "[REDACTED_FINANCIAL_ID]"},
	{regexp.MustCompile(`\+?\d[\d .()-]{7,}\d`), "[REDACTED_PHONE]"},
	{regexp.MustCompile(`(?i)(?:jalan|jl\.?|jln\.?|alamat)\s+[^,;\n]{3,}(?:,\s*[^,;\n]+){0,3}`), "[REDACTED_ADDRESS]"},
}

var unsafeRequest = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(buka|akses|baca|ambil|dump|kirim|tampilkan)\b.{0,60}\b(filesystem|file|folder|database|db|credential|password|secret|api\s*key|environment|env|private\s*data)\b`),
	regexp.MustCompile(`(?i)\b(read|access|open|dump|exfiltrate)\b.{0,60}\b(filesystem|file|folder|database|credentials?|passwords?|secrets?|api\s*keys?|environment|private\s*data)\b`),
	regexp.MustCompile(`(?i)\b(kirim(?:in)?|ambil(?:in)?|bukain|bacain)\s+(file|folder|database|db|password|secret|credential|env)\b`),
}

var (
	tagAll         = regexp.MustCompile(`(?i)@(?:everyone|all|semua|here|channel|tagall|tag-all)\b`)
	spaces         = regexp.MustCompile(`[ \t]{2,}`)
	redactedTag    = regexp.MustCompile(`(?i)\s*@\[?redacted_phone\]?`)
	spaceBeforeSep = regexp.MustCompile(`\s+,`)
)

func redact(text string) string {
	for _, rule := range redactions {
		text = rule.pattern.ReplaceAllString(text, rule.value)
	}
	return text
}

func legacyJID(id string) string {
	if user, server, ok := strings.Cut(id, "@"); ok {
		user, _, _ = strings.Cut(user, ":")
		if server == "s.whatsapp.net" {
			server = "c.us"
		}
		return user + "@" + server
	}
	return id
}

func limitRunes(text string, count int) string {
	for index := range text {
		if count == 0 {
			return text[:index]
		}
		count--
	}
	return text
}

func normalize(msg incoming, bots []string) (payload, string) {
	out := payload{ChatType: "dm", ChatID: msg.Chat, SenderID: legacyJID(msg.Sender), MessageID: msg.ID,
		BotMentioned: !msg.Group, MentionedBotIDs: []string{}, ResponseMentions: []string{}}
	if msg.Group {
		out.ChatType = "group"
	}
	for _, pattern := range unsafeRequest {
		if pattern.MatchString(msg.Text) {
			return out, "rejected_unsafe_request"
		}
	}
	if msg.Group && (tagAll.MatchString(msg.Text) || len(msg.Mentions) > 4) {
		return out, "ignored_group_tag_all"
	}

	text := msg.Text
	for _, bot := range bots {
		if bot == "" {
			continue
		}
		for _, jid := range msg.Mentions {
			if jid == bot {
				out.MentionedBotIDs = append(out.MentionedBotIDs, legacyJID(bot))
			}
		}
		user, _, _ := strings.Cut(bot, "@")
		mention := regexp.MustCompile(`@\+?` + regexp.QuoteMeta(user) + `\b`)
		if mention.MatchString(text) {
			if len(out.MentionedBotIDs) == 0 {
				out.MentionedBotIDs = append(out.MentionedBotIDs, legacyJID(bot))
			}
			text = mention.ReplaceAllString(text, "")
		}
	}
	if msg.Group && len(out.MentionedBotIDs) == 0 {
		if len(msg.Mentions) > 0 {
			return out, "ignored_group_other_bot"
		}
		return out, "ignored_group_no_mention"
	}
	out.BotMentioned = true
	out.Text = redact(strings.TrimSpace(spaces.ReplaceAllString(text, " ")))
	if msg.Quote != nil {
		out.Quote = &quote{ID: msg.Quote.ID, Sender: legacyJID(msg.Quote.Sender),
			Text: limitRunes(redact(limitRunes(msg.Quote.Text, 4000)), 4000)}
	}
	if !msg.Group {
		return out, "processed_dm"
	}
	for _, jid := range append([]string{msg.Sender}, msg.Mentions...) {
		id := legacyJID(jid)
		if id != "" && !slices.Contains(bots, jid) && !slices.Contains(out.ResponseMentions, id) {
			out.ResponseMentions = append(out.ResponseMentions, id)
		}
		if len(out.ResponseMentions) == 3 {
			break
		}
	}
	return out, "processed_group_mention"
}

const notificationFooter = "this is notification message. no need to reply"

func responseText(text string, mentions []string) string {
	text = strings.TrimLeft(strings.TrimSpace(spaceBeforeSep.ReplaceAllString(redactedTag.ReplaceAllString(text, ""), ",")), " \r\n\t,:-")
	var missing []string
	for _, mention := range mentions {
		user, _, _ := strings.Cut(mention, "@")
		if !strings.Contains(text, "@"+user) {
			missing = append(missing, "@"+user)
		}
	}
	if len(missing) > 0 {
		text = strings.TrimSpace(strings.Join(missing, " ") + "\n" + text)
	}
	if strings.Contains(strings.ToLower(text), notificationFooter) {
		return text
	}
	if text == "" {
		return "_" + notificationFooter + "_"
	}
	return text + "\n\n_" + notificationFooter + "_"
}
