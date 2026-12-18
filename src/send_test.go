package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.mau.fi/whatsmeow"
)

const testSendBody = `{"to":"628123456789","text":"Pengingat"}`

func callSend(handler http.Handler, token, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", key)
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	return out
}

func TestSendAuthenticationAndAllowlist(t *testing.T) {
	handler := newSendHandler("test-token", map[string]struct{}{"628123456789": {}}, func() bool { return true },
		func(context.Context, string, string) (string, error) {
			t.Fatal("invalid request reached WhatsApp")
			return "", nil
		})
	for _, tt := range []struct {
		token, key, body string
		want             int
	}{
		{"wrong", "job", testSendBody, 401},
		{"test-token", "", testSendBody, 400},
		{"test-token", "job", `{"to":"628000000000","text":"Pengingat"}`, 403},
		{"test-token", "job", `{"to":"123@g.us","text":"Pengingat"}`, 400},
		{"test-token", "job", testSendBody + "{}", 400},
	} {
		if got := callSend(handler, tt.token, tt.key, tt.body).Code; got != tt.want {
			t.Errorf("got %d, want %d", got, tt.want)
		}
	}
}

func TestSendIdempotencyAndReadiness(t *testing.T) {
	var ready atomic.Bool
	started, release := make(chan struct{}), make(chan struct{})
	handler := newSendHandler("test-token", map[string]struct{}{"628123456789": {}}, ready.Load,
		func(context.Context, string, string) (string, error) {
			close(started)
			<-release
			return "message-id", nil
		})
	send := func(body string) *httptest.ResponseRecorder { return callSend(handler, "test-token", "job", body) }
	if got := send(testSendBody).Code; got != 503 {
		t.Fatalf("offline: got %d", got)
	}
	ready.Store(true)
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- send(testSendBody) }()
	select {
	case <-started:
	case out := <-first:
		t.Fatalf("send did not start: %d %s", out.Code, out.Body)
	}
	pending := send(testSendBody)
	close(release)
	if pending.Code != 409 {
		t.Errorf("concurrent retry: got %d", pending.Code)
	}
	sent := <-first
	ready.Store(false)
	replay := send(testSendBody)
	if sent.Code != 200 || replay.Code != 200 || replay.Body.String() != sent.Body.String() {
		t.Errorf("first result %d %s, replay %d %s", sent.Code, sent.Body, replay.Code, replay.Body)
	}
	if got := send(strings.Replace(testSendBody, "Pengingat", "Changed", 1)).Code; got != 409 {
		t.Errorf("conflicting content: got %d", got)
	}
}

func TestSendUncertainResultIsNotRetried(t *testing.T) {
	calls := 0
	handler := newSendHandler("test-token", map[string]struct{}{"628123456789": {}}, func() bool { return true },
		func(context.Context, string, string) (string, error) {
			calls++
			return "", errors.New("no acknowledgment")
		})
	for range 2 {
		if got := callSend(handler, "test-token", "job", testSendBody).Code; got != 502 {
			t.Errorf("got %d, want 502", got)
		}
	}
	if calls != 1 {
		t.Errorf("WhatsApp calls: got %d, want 1", calls)
	}
}

func TestSendReturnsBusyWhileReplyOwnsSlot(t *testing.T) {
	gateway := newGateway(nil, nil, 0)
	gateway.sendSlot <- struct{}{}
	defer func() { <-gateway.sendSlot }()
	handler := newSendHandler("test-token", map[string]struct{}{"628123456789": {}}, func() bool { return true }, gateway.sendText)
	out := callSend(handler, "test-token", "job", testSendBody)
	if out.Code != 503 || !strings.Contains(out.Body.String(), "send_busy") {
		t.Fatalf("got %d %s, want 503 send_busy", out.Code, out.Body)
	}
}

func TestSendRetriesAfterSafeRejection(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"send_busy", errSendBusy},
		{"whatsapp_not_ready", whatsmeow.ErrNotLoggedIn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			handler := newSendHandler("test-token", map[string]struct{}{"628123456789": {}}, func() bool { return true },
				func(context.Context, string, string) (string, error) {
					calls++
					if calls == 1 {
						return "", tt.err
					}
					return "message-id", nil
				})
			first := callSend(handler, "test-token", "job", testSendBody)
			if first.Code != 503 || !strings.Contains(first.Body.String(), tt.name) {
				t.Fatalf("first send got %d %s, want 503 %s", first.Code, first.Body, tt.name)
			}
			retry := callSend(handler, "test-token", "job", testSendBody)
			if retry.Code != 200 || calls != 2 {
				t.Fatalf("retry got %d %s with %d calls, want 200 with 2 calls", retry.Code, retry.Body, calls)
			}
		})
	}
}
