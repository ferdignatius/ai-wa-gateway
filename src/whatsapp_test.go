package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestRecoveredMessageAndHistory(t *testing.T) {
	event := events.Message{
		Info: types.MessageInfo{ID: "message", MessageSource: types.MessageSource{
			Chat: types.NewJID("628123456789", types.DefaultUserServer),
		}},
		Message:      &waE2E.Message{Conversation: proto.String("halo")},
		SourceWebMsg: &waWeb.WebMessageInfo{},
	}
	if _, ok := parseIncoming(&event, "628123456789@s.whatsapp.net"); ok {
		t.Fatal("accepted ordinary history")
	}
	event.UnavailableRequestID = "recovery"
	if _, ok := parseIncoming(&event, "628123456789@s.whatsapp.net"); !ok {
		t.Fatal("rejected recovered message")
	}
	event.Info.IsFromMe = true
	if _, ok := parseIncoming(&event, "628123456789@s.whatsapp.net"); ok {
		t.Fatal("accepted own recovered message")
	}
}

func TestUnknownLIDStaysTyped(t *testing.T) {
	p, _ := normalize(incoming{
		Chat: "111@lid", Sender: "111@lid", ID: "m", Text: "halo",
		Quote: &quote{Sender: "222:2@lid", ID: "q"},
	}, nil)
	if p.SenderID != "111@lid" || p.ChatID != "111@lid" || p.Quote.Sender != "222@lid" {
		t.Fatalf("raw LID was mistaken for a phone: %+v, quote=%+v", p, p.Quote)
	}
}

func TestAllowedSenders(t *testing.T) {
	list, err := parseAllowedUsers(" +628123456789, 628987654321 ")
	if err != nil {
		t.Fatal(err)
	}
	gateway := newGateway(nil, nil, 0)
	gateway.allowedUsers = list
	for _, tt := range []struct {
		name   string
		sender string
		group  bool
		want   bool
	}{
		{"listed phone", "628123456789@s.whatsapp.net", false, true},
		{"unlisted phone", "628100000000@s.whatsapp.net", false, false},
		{"unresolved LID", "628123456789@lid", false, false},
		{"group policy is separate", "628100000000@s.whatsapp.net", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := gateway.allowsSender(incoming{Sender: tt.sender, Group: tt.group}); got != tt.want {
				t.Fatalf("allowsSender = %t; want %t", got, tt.want)
			}
		})
	}
	gateway.allowedUsers = nil
	if gateway.allowsSender(incoming{Sender: "628123456789@s.whatsapp.net"}) {
		t.Fatal("empty allowlist must deny DM")
	}
	for _, invalid := range []string{"*", "628123456789@lid", "08123456789", "628123456789,,628987654321"} {
		if _, err := parseAllowedUsers(invalid); err == nil {
			t.Error("invalid allowlist entry was accepted")
		}
	}
}

func TestRecoveredDMDedupAcrossChatAddressForms(t *testing.T) {
	gateway := newGateway(nil, nil, 0)
	now := time.Now()
	msg := incoming{Chat: "628123456789@s.whatsapp.net", Sender: "628123456789@s.whatsapp.net", ID: "message"}
	if got := gateway.guard.accept(msg, 0, now, true); got != "" {
		t.Fatal(got)
	}
	msg.Chat = "111@lid"
	if got := gateway.guard.accept(msg, 0, now, true); got != "reject_duplicate" {
		t.Fatalf("got %q, want reject_duplicate for alternate chat address", got)
	}
}

func TestGatewayDispatchesOnlyVerifiedRecoveredDM(t *testing.T) {
	ctx := t.Context()
	store, err := openDeviceStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	device := store.NewDevice()
	device.LIDs = store.LIDMap
	phone := types.NewJID("628123456789", types.DefaultUserServer)
	lid := types.NewJID("555", types.HiddenUserServer)
	if err := device.LIDs.PutLIDMapping(ctx, lid, phone); err != nil {
		t.Fatal(err)
	}
	var delivered atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p payload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil ||
			p.ChatID != lid.String() || p.SenderID != "628123456789@c.us" {
			t.Errorf("unexpected webhook payload %+v: %v", p, err)
		}
		delivered.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	g := newGateway(whatsmeow.NewClient(device, nil), newBackend(server.URL, "test", "hermes", "", time.Second), 0)
	g.allowedUsers = map[string]struct{}{phone.User: {}}
	event := events.Message{
		Info: types.MessageInfo{ID: "real", MessageSource: types.MessageSource{
			Chat: lid, Sender: lid,
		}},
		Message:              &waE2E.Message{Conversation: proto.String("halo")},
		SourceWebMsg:         &waWeb.WebMessageInfo{},
		UnavailableRequestID: "recovery",
	}
	g.enqueue(ctx, &event)
	event.Info.Chat, event.Info.Sender = phone, phone
	g.enqueue(ctx, &event)
	event.Info.ID = "unknown"
	event.Info.Chat = types.NewJID(phone.User, types.HiddenUserServer)
	event.Info.Sender = event.Info.Chat
	g.enqueue(ctx, &event)
	workersDone := g.startWorkers(ctx)
	g.stopAccepting()
	select {
	case <-workersDone:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not drain queued message")
	}
	if got := delivered.Load(); got != 1 {
		t.Fatalf("backend received %d requests; want one", got)
	}
}

func TestWhatsAppEventFilteringAndQuote(t *testing.T) {
	msg := &events.Message{
		Info: types.MessageInfo{ID: "id", MessageSource: types.MessageSource{
			Chat: types.NewJID("group", types.GroupServer), Sender: types.NewJID("17", types.HiddenUserServer),
		}},
		Message: &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("@99 caption"),
				ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"99:2@lid"}, StanzaID: proto.String("prior"),
					Participant: proto.String("17@lid"), QuotedMessage: &waE2E.Message{Conversation: proto.String("kutipan")}},
			},
		}}},
	}
	input, ok := parseIncoming(msg, "628123456789@s.whatsapp.net")
	if !ok || input.Quote == nil || input.Quote.ID != "prior" || input.Quote.Text != "kutipan" {
		t.Fatalf("caption or quote lost: %+v", input)
	}
	p, action := normalize(input, []string{"99@lid"})
	if action != "processed_group_mention" || p.Text != "caption" || len(p.ResponseMentions) != 1 ||
		p.ResponseMentions[0] != "628123456789@c.us" {
		t.Fatalf("action=%s payload=%+v", action, p)
	}
	msg.Info.IsFromMe = true
	if _, ok := parseIncoming(msg, "17@lid"); ok {
		t.Fatal("self-message accepted")
	}
	msg.Info.IsFromMe = false
	msg.Message = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}
	if _, ok := parseIncoming(msg, "17@lid"); ok {
		t.Fatal("image without caption accepted")
	}
}

func TestConcurrentDedupAndRateLimit(t *testing.T) {
	g := newGateway(nil, nil, 0)
	now := time.Now()
	event := incoming{Chat: "chat", Sender: "sender", ID: "same"}
	var count atomic.Int32
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			if g.guard.accept(event, 0, now, true) == "" {
				count.Add(1)
			}
		})
	}
	wg.Wait()
	if count.Load() != 1 {
		t.Fatalf("accepted %d executions", count.Load())
	}
	event.ID = "one"
	if got := g.guard.accept(event, 1, now, true); got != "" {
		t.Fatal(got)
	}
	event.ID = "two"
	if got := g.guard.accept(event, 1, now, true); got != "message_dropped_rate_limit" {
		t.Fatal(got)
	}
	if got := g.guard.accept(event, 1, now.Add(time.Hour), true); got != "" {
		t.Fatal(got)
	}
}

func TestGatewayWorkersStopOnCancel(t *testing.T) {
	for range 50 {
		ctx, cancel := context.WithCancel(t.Context())
		g := newGateway(nil, nil, 0)
		g.startWorkers(ctx)
		cancel()
		stopped := make(chan struct{})
		go func() {
			g.workers.Wait()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("gateway workers failed to stop")
		}
	}
}

func TestGatewayQueuesOnlyEligibleMessages(t *testing.T) {
	store, err := openDeviceStore(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	g := newGateway(whatsmeow.NewClient(store.NewDevice(), nil), nil, 1)
	sender := types.NewJID("628123456789", types.DefaultUserServer)
	group := types.NewJID("123", types.GroupServer)
	g.allowedUsers = map[string]struct{}{sender.User: {}}
	send := func(chat, from types.JID, id, text string) {
		g.enqueue(t.Context(), &events.Message{
			Info:    types.MessageInfo{ID: id, MessageSource: types.MessageSource{Chat: chat, Sender: from}},
			Message: &waE2E.Message{Conversation: proto.String(text)},
		})
	}
	send(group, sender, "group", "no mention")
	send(sender, types.NewJID("456", types.DefaultUserServer), "blocked", "hello")
	send(sender, sender, "empty", "")
	send(sender, sender, "valid", "hello")
	send(sender, sender, "valid", "hello")
	send(sender, sender, "limited", "hello again")
	if got := g.pending.Load(); got != 1 {
		t.Fatalf("queued %d messages, want one", got)
	}
}

func TestDeviceStoreReopens(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := openDeviceStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	device, err := store.GetFirstDevice(ctx)
	if err != nil || device.ID != nil {
		t.Fatalf("expected initially unpaired device: %v", err)
	}
	id := types.NewADJID("628123456789", 0, 2)
	device.ID = &id
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details: []byte{1}, AccountSignature: make([]byte, 64),
		AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64),
	}
	if err := device.Save(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openDeviceStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.GetFirstDevice(ctx)
	if err != nil || got.GetJID() != id {
		t.Fatalf("local SQLite device did not survive reopen: %v", err)
	}
}

func TestBackendURLProtection(t *testing.T) {
	for _, raw := range []string{"ftp://example.com", "http://u:p@example.com", "http://localhost.", "http://127.2.3.4", "http://[::ffff:127.0.0.1]", "http://169.254.169.254"} {
		if err := validateBackendURL(raw, false); err == nil {
			t.Errorf("unexpected allowed address %q", raw)
		}
	}
	if err := validateBackendURL("http://127.0.0.1:8642", true); err != nil {
		t.Fatal(err)
	}
}

func TestBackendDoesNotForwardBearerOnRedirect(t *testing.T) {
	var requests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	b := newBackend(source.URL, "test-token", "hermes", "", time.Second)
	if _, err := b.send(context.Background(), payload{}); err == nil || requests.Load() != 0 {
		t.Fatalf("unexpected redirect result: err=%v forwarded=%d", err, requests.Load())
	}
}

func TestBackendBlocksPrivateResolvedAddress(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		count.Add(1)
	}))
	defer server.Close()
	b := newBackend(server.URL, "test-token", "hermes", "", time.Second)
	b.client.Transport = backendTransport(false)
	if _, err := b.send(t.Context(), payload{}); err == nil || count.Load() != 0 {
		t.Fatalf("private destination contacted: err=%v requests=%d", err, count.Load())
	}
}

func TestHealthContract(t *testing.T) {
	var ready atomic.Bool
	g := newGateway(nil, nil, 0)
	g.pending.Store(2)
	g.queueDropped.Store(3)
	backend := newBackend("", "", "", "", time.Second)
	handler := healthHandler(&ready, g, backend)
	for _, tt := range []struct {
		path   string
		status int
	}{{"/readyz", 503}, {"/healthz", 200}, {"/other", 404}} {
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, httptest.NewRequest("GET", tt.path, nil))
		if out.Code != tt.status {
			t.Fatalf("%s: got %d, want %d", tt.path, out.Code, tt.status)
		}
	}
	ready.Store(true)
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, httptest.NewRequest("GET", "/readyz", nil))
	var body map[string]any
	if err := json.NewDecoder(out.Body).Decode(&body); err != nil || out.Code != 200 || body["ready"] != true ||
		body["pending"] != float64(2) || body["version"] != version ||
		body["backend_status"] != "unknown" || body["queue_dropped"] != float64(3) {
		t.Fatalf("unexpected health contract: %v (%v)", body, err)
	}
	g.stopAccepting()
	out = httptest.NewRecorder()
	handler.ServeHTTP(out, httptest.NewRequest("GET", "/readyz", nil))
	if out.Code != http.StatusServiceUnavailable {
		t.Fatalf("gateway advertised readiness during drain: %d", out.Code)
	}
}
