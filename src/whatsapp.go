package main

import (
	"container/list"
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func messageText(msg *waE2E.Message) (string, *waE2E.ContextInfo) {
	for msg != nil {
		switch {
		case msg.GetEphemeralMessage() != nil:
			msg = msg.GetEphemeralMessage().GetMessage()
		case msg.GetViewOnceMessage() != nil:
			msg = msg.GetViewOnceMessage().GetMessage()
		case msg.GetViewOnceMessageV2() != nil:
			msg = msg.GetViewOnceMessageV2().GetMessage()
		case msg.GetDocumentWithCaptionMessage() != nil:
			msg = msg.GetDocumentWithCaptionMessage().GetMessage()
		case msg.GetConversation() != "":
			return msg.GetConversation(), nil
		case msg.GetExtendedTextMessage() != nil:
			part := msg.GetExtendedTextMessage()
			return part.GetText(), part.GetContextInfo()
		case msg.GetImageMessage() != nil:
			part := msg.GetImageMessage()
			return part.GetCaption(), part.GetContextInfo()
		case msg.GetVideoMessage() != nil:
			part := msg.GetVideoMessage()
			return part.GetCaption(), part.GetContextInfo()
		case msg.GetDocumentMessage() != nil:
			part := msg.GetDocumentMessage()
			return part.GetCaption(), part.GetContextInfo()
		default:
			return "", nil
		}
	}
	return "", nil
}

func isLiveMessage(event *events.Message) bool {
	info := event.Info
	// Recovered messages carry an explicit request ID, unlike ordinary history.
	return !info.IsFromMe && info.ID != "" && info.Edit == types.EditAttributeEmpty &&
		!event.IsEdit && (event.SourceWebMsg == nil || event.UnavailableRequestID != "")
}

func parseIncoming(event *events.Message, sender string) (incoming, bool) {
	if !isLiveMessage(event) {
		return incoming{}, false
	}
	info := event.Info
	switch info.Chat.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.GroupServer:
	default:
		return incoming{}, false
	}
	text, contextInfo := messageText(event.Message)
	if text == "" {
		return incoming{}, false
	}
	msg := incoming{Chat: info.Chat.String(), Sender: sender, ID: info.ID,
		Group: info.Chat.Server == types.GroupServer, Text: text}
	for _, raw := range contextInfo.GetMentionedJID() {
		if jid, err := types.ParseJID(raw); err == nil && !jid.IsEmpty() {
			msg.Mentions = append(msg.Mentions, jid.ToNonAD().String())
		}
	}
	if contextInfo.GetQuotedMessage() != nil {
		quoted, _ := messageText(contextInfo.GetQuotedMessage())
		msg.Quote = &quote{ID: contextInfo.GetStanzaID(), Sender: contextInfo.GetParticipant(), Text: quoted}
	}
	return msg, true
}

type senderWindow struct {
	start time.Time
	count int
}

type admission struct {
	mu      sync.Mutex
	seen    map[string]struct{}
	order   list.List
	senders map[string]senderWindow
	sweep   time.Time
}

type seenEntry struct {
	id      string
	expires time.Time
}

func (a *admission) accept(msg incoming, rate int, now time.Time, remember bool) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if rate > 0 {
		if !now.Before(a.sweep) {
			for id, entry := range a.senders {
				if now.Sub(entry.start) >= time.Hour {
					delete(a.senders, id)
				}
			}
			a.sweep = now.Add(time.Minute)
		}
		sender := msg.Sender
		if sender == "" {
			sender = msg.Chat
		}
		window := a.senders[sender]
		if now.Sub(window.start) >= time.Hour {
			window = senderWindow{start: now}
		}
		if window.count >= rate {
			return "message_dropped_rate_limit"
		}
		window.count++
		a.senders[sender] = window
	}
	if !remember {
		return ""
	}
	for item := a.order.Front(); item != nil; item = a.order.Front() {
		entry := item.Value.(seenEntry)
		if now.Before(entry.expires) {
			break
		}
		a.order.Remove(item)
		delete(a.seen, entry.id)
	}
	scope := msg.Chat
	if !msg.Group && msg.Sender != "" {
		scope = msg.Sender
	}
	id := scope + "\x00" + msg.ID
	if _, duplicate := a.seen[id]; duplicate {
		return "reject_duplicate"
	}
	if len(a.seen) >= 10000 {
		entry := a.order.Remove(a.order.Front()).(seenEntry)
		delete(a.seen, entry.id)
	}
	a.seen[id] = struct{}{}
	a.order.PushBack(seenEntry{id, now.Add(24 * time.Hour)})
	return ""
}

type whatsappGateway struct {
	client       *whatsmeow.Client
	backend      *httpBackend
	rate         int
	allowedUsers map[string]struct{}
	guard        admission
	pending      atomic.Int32
	queueDropped atomic.Uint64
	queueMu      sync.Mutex
	stopping     atomic.Bool
	sendSlot     chan struct{}
	queues       [4]chan queuedMessage
	workers      sync.WaitGroup
}

type queuedMessage struct {
	info      types.MessageInfo
	payload   payload
	addresses map[string]string
}

func parseAllowedUsers(raw string) (map[string]struct{}, error) {
	users := make(map[string]struct{})
	if strings.TrimSpace(raw) == "" {
		return users, nil
	}
	for _, entry := range strings.Split(raw, ",") {
		phone := strings.TrimPrefix(strings.TrimSpace(entry), "+")
		if !validPhone(phone) {
			return nil, errors.New("WHATSAPP_ALLOWED_USERS must contain comma-separated international phone numbers")
		}
		users[phone] = struct{}{}
	}
	return users, nil
}

func validPhone(phone string) bool {
	return phone != "" && len(phone) <= 15 && phone[0] != '0' && !strings.ContainsFunc(phone, func(r rune) bool {
		return r < '0' || r > '9'
	})
}

func (g *whatsappGateway) sendText(ctx context.Context, phone, text string) (string, error) {
	select {
	case g.sendSlot <- struct{}{}:
		defer func() { <-g.sendSlot }()
	default:
		return "", errSendBusy
	}
	if g.stopping.Load() || !g.client.IsConnected() || !g.client.IsLoggedIn() {
		return "", whatsmeow.ErrNotLoggedIn
	}
	jid := types.NewJID(phone, types.DefaultUserServer)
	response, err := g.client.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(text)},
		whatsmeow.SendRequestExtra{Timeout: sendTimeout})
	return response.ID, err
}

func (g *whatsappGateway) allowsSender(msg incoming) bool {
	if msg.Group {
		return true
	}
	sender, err := types.ParseJID(msg.Sender)
	if err != nil || sender.Server != types.DefaultUserServer {
		return false
	}
	_, allowed := g.allowedUsers[sender.User]
	return allowed
}

func newGateway(client *whatsmeow.Client, backend *httpBackend, rate int) *whatsappGateway {
	g := &whatsappGateway{client: client, backend: backend, rate: rate,
		sendSlot: make(chan struct{}, 1),
		guard:    admission{seen: make(map[string]struct{}), senders: make(map[string]senderWindow)}}
	for index := range g.queues {
		g.queues[index] = make(chan queuedMessage, 25)
	}
	return g
}

func (g *whatsappGateway) startWorkers(ctx context.Context) <-chan struct{} {
	for _, queue := range g.queues {
		g.workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job, open := <-queue:
					if !open || ctx.Err() != nil {
						return
					}
					if err := g.respond(ctx, job.info, job.payload, job.addresses); err != nil && ctx.Err() == nil {
						logEvent("message_processing_failed", "error", err.Error(), "chat_type", job.payload.ChatType)
					}
					g.pending.Add(-1)
				}
			}
		})
	}
	done := make(chan struct{})
	go func() {
		g.workers.Wait()
		close(done)
	}()
	return done
}

func (g *whatsappGateway) stopAccepting() {
	g.queueMu.Lock()
	defer g.queueMu.Unlock()
	if g.stopping.Swap(true) {
		return
	}
	for _, queue := range g.queues {
		close(queue)
	}
}

func (g *whatsappGateway) queueMessage(ctx context.Context, msg incoming, job queuedMessage) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(msg.Chat))
	queue := g.queues[int(hash.Sum32()%uint32(len(g.queues)))]
	g.queueMu.Lock()
	defer g.queueMu.Unlock()
	if g.stopping.Load() || ctx.Err() != nil {
		return "message_dropped_stopping"
	}
	if g.pending.Load() >= 100 || len(queue) == cap(queue) {
		g.queueDropped.Add(1)
		return "message_dropped_queue_full"
	}
	if rejected := g.guard.accept(msg, g.rate, time.Now(), true); rejected != "" {
		return rejected
	}
	g.pending.Add(1)
	queue <- job
	return ""
}

func (g *whatsappGateway) resolvePhone(ctx context.Context, jid types.JID) types.JID {
	jid = jid.ToNonAD()
	if jid.Server == types.HiddenUserServer {
		if phone, err := g.client.Store.LIDs.GetPNForLID(ctx, jid); err == nil && !phone.IsEmpty() && phone.Server == types.DefaultUserServer {
			return phone.ToNonAD()
		}
	}
	return jid
}

func (g *whatsappGateway) enqueue(ctx context.Context, event *events.Message) {
	info := event.Info
	sender := info.Sender.ToNonAD()
	msg, valid := parseIncoming(event, sender.String())
	if !valid {
		return
	}
	if info.SenderAlt.Server == types.DefaultUserServer && sender.Server == types.HiddenUserServer {
		sender = info.SenderAlt.ToNonAD()
	} else {
		sender = g.resolvePhone(ctx, sender)
	}
	msg.Sender = sender.String()
	if !g.allowsSender(msg) {
		logEvent("message_dropped_dm_not_allowed")
		return
	}
	if msg.Quote != nil {
		if author, err := types.ParseJID(msg.Quote.Sender); err == nil && !author.IsEmpty() {
			msg.Quote.Sender = g.resolvePhone(ctx, author).String()
		}
	}
	// Map transport JIDs before normalizing the webhook payload for legacy consumers.
	addresses := map[string]string{legacyJID(msg.Sender): info.Sender.ToNonAD().String()}
	for index, raw := range msg.Mentions {
		jid, _ := types.ParseJID(raw)
		msg.Mentions[index] = g.resolvePhone(ctx, jid).String()
		key := legacyJID(msg.Mentions[index])
		if _, present := addresses[key]; !present {
			addresses[key] = raw
		}
	}
	botPN := g.client.Store.GetJID().ToNonAD().String()
	botLID := g.client.Store.GetLID().ToNonAD().String()
	bots := []string{botPN, botLID}
	p, action := normalize(msg, bots)
	if action == "ignored_group_no_mention" {
		return
	}
	if action != "processed_dm" && action != "processed_group_mention" {
		logEvent(action, "chat_type", p.ChatType, "message_id", p.MessageID)
		return
	}
	if rejected := g.queueMessage(ctx, msg, queuedMessage{info: info, payload: p, addresses: addresses}); rejected != "" {
		logEvent(rejected)
		return
	}
	logEvent(action, "chat_type", p.ChatType, "message_id", p.MessageID)
	if msg.Text != redact(msg.Text) || (msg.Quote != nil && msg.Quote.Text != redact(msg.Quote.Text)) {
		logEvent("redacted_sensitive_data", "chat_type", p.ChatType)
	}
	if p.Quote == nil {
		logEvent("reply_context_missing", "chat_type", p.ChatType)
	} else {
		logEvent("reply_context_found", "chat_type", p.ChatType)
	}
}

func (g *whatsappGateway) respond(ctx context.Context, info types.MessageInfo, p payload, addresses map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_ = g.client.MarkRead(ctx, []types.MessageID{info.ID}, time.Now(), info.Chat, info.Sender)
	_ = g.client.SendChatPresence(ctx, info.Chat, types.ChatPresenceComposing, types.ChatPresenceMediaText)
	defer func() {
		_ = g.client.SendChatPresence(ctx, info.Chat, types.ChatPresencePaused, types.ChatPresenceMediaText)
	}()
	text, err := g.backend.send(ctx, p)
	if err != nil || text == "" {
		return err
	}
	_ = g.client.SendChatPresence(ctx, info.Chat, types.ChatPresenceComposing, types.ChatPresenceMediaText)
	timer := time.NewTimer(time.Second + rand.N(2*time.Second))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	reply := responseText(text, p.ResponseMentions)
	out := &waE2E.Message{Conversation: proto.String(reply)}
	var mentions []string
	for _, id := range p.ResponseMentions {
		if address := addresses[id]; address != "" {
			mentions = append(mentions, address)
		}
	}
	if len(mentions) != 0 {
		out = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String(reply), ContextInfo: &waE2E.ContextInfo{MentionedJID: mentions},
		}}
	}
	select {
	case g.sendSlot <- struct{}{}:
		defer func() { <-g.sendSlot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := g.client.SendMessage(ctx, info.Chat, out); err != nil {
		if len(mentions) != 0 {
			logEvent("response_sender_mention_failed", "chat_type", p.ChatType)
			if errors.Is(err, whatsmeow.ErrServerReturnedError) {
				if _, retryErr := g.client.SendMessage(ctx, info.Chat, &waE2E.Message{Conversation: proto.String(reply)}); retryErr == nil {
					return nil
				}
			}
		}
		return errors.New("WhatsApp send failed; delivery unknown")
	}
	if len(mentions) != 0 {
		logEvent("response_sender_mention_added", "chat_type", p.ChatType)
	}
	return nil
}

func logEvent(event string, attrs ...any) {
	slog.Info(event, append([]any{"event", event}, attrs...)...)
}
