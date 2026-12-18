package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func backendTransport(allowPrivate bool) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if allowPrivate {
		return transport
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			ip = ip.Unmap()
			if ip.IsPrivate() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() {
				return nil, errors.New("backend hostname resolves to a private network")
			}
		}
		lastErr := errors.New("backend hostname has no address")
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
	return transport
}

type httpBackend struct {
	url, token, model, systemPrompt string
	completions                     bool
	client                          *http.Client
	mu                              sync.Mutex
	failures                        int
	openUntil                       time.Time
	lastStatus                      string
}

func newBackend(endpoint, token, model, prompt string, timeout time.Duration) *httpBackend {
	parsed, _ := url.Parse(endpoint)
	return &httpBackend{url: endpoint, token: token, model: model, systemPrompt: prompt,
		completions: parsed != nil && strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/chat/completions"),
		client: &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}}
}

func (b *httpBackend) status() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if time.Now().Before(b.openUntil) {
		return "circuit_open"
	}
	if b.lastStatus == "" {
		return "unknown"
	}
	return b.lastStatus
}

type completionMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (b *httpBackend) send(ctx context.Context, msg payload) (string, error) {
	var request any = msg
	if b.completions {
		text := msg.Text
		if msg.Quote != nil && msg.Quote.Text != "" {
			text = fmt.Sprintf("[In reply to: \"%s\"]\n%s", msg.Quote.Text, text)
		}
		text = strings.TrimSpace(text)
		if text == "" {
			text = "Halo"
		}
		messages := make([]completionMessage, 0, 2)
		if b.systemPrompt != "" {
			messages = append(messages, completionMessage{Role: "system", Content: b.systemPrompt})
		}
		messages = append(messages, completionMessage{Role: "user", Content: text})
		request = struct {
			Model    string              `json:"model"`
			Messages []completionMessage `json:"messages"`
		}{b.model, messages}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	if len(body) > 64*1024 {
		return "", errors.New("backend payload too large")
	}
	for attempt := range 3 {
		b.mu.Lock()
		open := time.Now().Before(b.openUntil)
		b.mu.Unlock()
		if open {
			return "", errors.New("backend circuit open")
		}
		text, retry, err := b.request(ctx, msg.ChatID, body)
		b.mu.Lock()
		var rejected backendRejection
		if err == nil {
			b.failures = 0
			b.openUntil = time.Time{}
			b.lastStatus = "ok"
		} else if ctx.Err() == nil {
			if errors.As(err, &rejected) {
				b.lastStatus = "request_rejected"
			} else {
				b.lastStatus = "failed"
				b.failures++
				if b.failures >= 5 && !time.Now().Before(b.openUntil) {
					b.openUntil = time.Now().Add(30 * time.Second)
					logEvent("backend_circuit_open", "cooldown_ms", 30000)
				}
			}
		}
		b.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			logEvent("backend_request_failed", "attempt", attempt, "retrying", retry && attempt < 2, "error", err.Error())
		}
		if !retry || attempt == 2 || ctx.Err() != nil {
			return text, err
		}
		timer := time.NewTimer(time.Duration(250<<attempt)*time.Millisecond + rand.N(100*time.Millisecond))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		}
	}
	return "", errors.New("backend retries exhausted")
}

type backendRejection int

func (status backendRejection) Error() string {
	return fmt.Sprintf("backend HTTP %d", status)
}

func (b *httpBackend) request(ctx context.Context, chatID string, body []byte) (string, bool, error) {
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return "", false, errors.New("invalid backend request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.token)
	if chatID != "" {
		req.Header.Set("X-Hermes-Session-Key", chatID)
		req.Header.Set("X-Hermes-Session-Id", chatID)
	}
	res, err := b.client.Do(req)
	if err != nil {
		var dialError *net.OpError
		if !connected.Load() && errors.As(err, &dialError) && dialError.Op == "dial" {
			return "", true, errors.New("backend connection not established")
		}
		return "", false, errors.New("backend request failed; delivery unknown")
	}
	defer res.Body.Close()
	if res.StatusCode >= 500 {
		return "", false, fmt.Errorf("backend HTTP %d; delivery unknown", res.StatusCode)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", false, backendRejection(res.StatusCode)
	}
	const maxBytes = 128 * 1024
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil || len(raw) > maxBytes {
		return "", false, errors.New("backend response unreadable or too large")
	}
	text, err := responseBody(raw)
	return text, false, err
}

func responseBody(body []byte) (string, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return "", nil
	}
	var plain string
	if json.Unmarshal(body, &plain) == nil {
		return checkedReply(plain)
	}
	var object struct {
		Choices []struct {
			Message completionMessage
			Text    string
		}
		Text, Reply, Message, Response, Content json.RawMessage
	}
	if err := json.Unmarshal(body, &object); err != nil {
		return "", errors.New("invalid backend JSON response")
	}
	if len(object.Choices) > 0 {
		choice := object.Choices[0]
		if choice.Message.Content != "" {
			return checkedReply(choice.Message.Content)
		}
		if choice.Text != "" {
			return checkedReply(choice.Text)
		}
	}
	for _, raw := range []json.RawMessage{object.Text, object.Reply, object.Message, object.Response, object.Content} {
		if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &plain) == nil {
			return checkedReply(plain)
		}
	}
	return "", nil
}

func checkedReply(text string) (string, error) {
	if limitRunes(text, 16*1024) != text {
		return "", errors.New("backend response too large")
	}
	return strings.TrimSpace(text), nil
}
