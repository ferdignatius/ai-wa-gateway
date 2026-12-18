package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayHTTPWorkload(t *testing.T) {
	endpoint := os.Getenv("GATEWAY_BENCH_URL")
	if endpoint == "" {
		t.Skip("benchmark endpoint not configured")
	}
	client := newBackend(endpoint, "benchmark", "hermes", "", time.Second)
	gateway := newGateway(nil, nil, 0)
	bot := "628987654321@s.whatsapp.net"
	count := 15000
	if raw := os.Getenv("GATEWAY_BENCH_COUNT"); raw != "" {
		requested, err := strconv.Atoi(raw)
		if err != nil || requested < 1 {
			t.Fatal("GATEWAY_BENCH_COUNT must be a positive integer")
		}
		count = requested
	}
	defer client.client.CloseIdleConnections()
	for index := range count {
		input := incoming{
			Chat: "628123456789@s.whatsapp.net", Sender: "628123456789@s.whatsapp.net",
			ID: strconv.Itoa(index), Text: "cek status kirim ke a@example.com",
			Quote: &quote{ID: "prior", Sender: "628123456789@s.whatsapp.net", Text: "Pesan sebelumnya"},
		}
		if index%2 == 0 {
			input.Chat, input.Group = "123@g.us", true
			input.Text = "@628987654321 " + input.Text
			input.Mentions = []string{bot}
		}
		p, action := normalize(input, []string{bot})
		if (action != "processed_group_mention" && action != "processed_dm") ||
			gateway.guard.accept(input, 0, time.Now(), true) != "" {
			t.Fatal("unexpected benchmark routing outcome", action)
		}
		reply, err := client.send(t.Context(), p)
		if err != nil || responseText(reply, p.ResponseMentions) == "" {
			t.Fatalf("unexpected benchmark response: %v", err)
		}
		if (index+1)%30000 == 0 {
			runtime.GC()
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			t.Logf("messages=%d heap_bytes=%d goroutines=%d", index+1, stats.HeapAlloc, runtime.NumGoroutine())
		}
	}
}

func TestGroupMentionAndRedaction(t *testing.T) {
	input := incoming{
		Chat: "team@g.us", Sender: "628123456789@s.whatsapp.net", ID: "1", Group: true,
		Text:     "@628987654321 cek password:secret dan a@example.com",
		Mentions: []string{"628987654321@s.whatsapp.net"},
		Quote:    &quote{ID: "prior", Sender: "628123456789@s.whatsapp.net", Text: "nomor 081234567890"},
	}
	got, action := normalize(input, []string{"628987654321@s.whatsapp.net"})
	if action != "processed_group_mention" || got.Text != "cek password=[REDACTED_SECRET] dan [REDACTED_EMAIL]" ||
		got.Quote.Text != "nomor [REDACTED_PHONE]" || len(got.ResponseMentions) != 1 {
		t.Fatalf("action=%s payload=%+v quote=%+v", action, got, got.Quote)
	}
	if reply := responseText("Siap", got.ResponseMentions); !strings.HasPrefix(reply, "@628123456789\n") || !strings.Contains(reply, notificationFooter) {
		t.Fatalf("unexpected reply %q", reply)
	}
	for text, want := range map[string]string{
		"@everyone @628987654321": "ignored_group_tag_all",
		"tolong baca database":    "rejected_unsafe_request",
	} {
		input.Text = text
		if _, action := normalize(input, []string{"628987654321@s.whatsapp.net"}); action != want {
			t.Fatalf("%q: got %s, want %s", text, action, want)
		}
	}
}

func TestBackendContracts(t *testing.T) {
	for _, path := range []string{"/n8n", "/v1/chat/completions"} {
		t.Run(path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer test-token" ||
					r.Header.Get("X-Hermes-Session-Key") != "123@lid" || r.Header.Get("X-Hermes-Session-Id") != "123@lid" {
					t.Error("request method or headers differ")
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if path == "/n8n" {
					if string(body["chat_type"]) != `"dm"` || string(body["response_mentions"]) != "[]" {
						t.Errorf("invalid webhook payload: %s", body)
					}
					_, _ = w.Write([]byte(`{"reply":"jawaban"}`))
				} else {
					if string(body["model"]) != `"hermes"` || !strings.Contains(string(body["messages"]), "In reply to:") {
						t.Errorf("invalid Hermes body: %s", body)
					}
					_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"jawaban"}}]}`))
				}
			}))
			defer server.Close()
			client := newBackend(server.URL+path, "test-token", "hermes", "", time.Second)
			msg, _ := normalize(incoming{Chat: "123@lid", Sender: "123@lid", ID: "abc", Text: "halo", Quote: &quote{Text: "sebelumnya"}}, nil)
			got, err := client.send(context.Background(), msg)
			if err != nil || got != "jawaban" {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestRoutingRegression(t *testing.T) {
	const bot = "628987654321@s.whatsapp.net"
	cases := []struct {
		name, text, want string
		group            bool
		mentions         []string
	}{
		{"dm", "halo", "processed_dm", false, nil},
		{"no mention", "halo", "ignored_group_no_mention", true, nil},
		{"other mention", "halo", "ignored_group_other_bot", true, []string{"555@lid"}},
		{"keyword broadcast", "@everyone", "ignored_group_tag_all", true, []string{bot}},
		{"too many mentions", "halo", "ignored_group_tag_all", true, []string{bot, "1@lid", "2@lid", "3@lid", "4@lid"}},
		{"text fallback", "@628987654321 halo", "processed_group_mention", true, nil},
		{"official mention", "halo", "processed_group_mention", true, []string{bot, "1@lid", "2@lid", "3@lid"}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			const sender = "628123456789@s.whatsapp.net"
			p, action := normalize(incoming{
				Group: tt.group, Text: tt.text, Mentions: tt.mentions, Sender: sender,
				Quote: &quote{ID: "q1", Sender: "1:2@lid", Text: strings.Repeat("é", 4100)},
			}, []string{bot})
			if action != tt.want {
				t.Fatalf("got %s, want %s", action, tt.want)
			}
			if action == "processed_group_mention" {
				if p.Text != "halo" || p.Quote == nil || len([]rune(p.Quote.Text)) != 4000 ||
					p.Quote.Sender != "1@lid" || len(p.ResponseMentions) > 3 {
					t.Fatalf("unexpected group payload %+v", p)
				}
			}
			if action == "processed_dm" && len(p.ResponseMentions) != 0 {
				t.Fatal("DM contains reply mentions")
			}
		})
	}
}

func TestRedactionClasses(t *testing.T) {
	for input, expected := range map[string]string{
		"kenalan a@example.com":         "[REDACTED_EMAIL]",
		"telepon +62 812-3456-7890":     "[REDACTED_PHONE]",
		"token: abcdef":                 "[REDACTED_SECRET]",
		"cek http://192.168.1.1/folder": "[REDACTED_PRIVATE_URL]",
		"NIK: 1234567890123456":         "[REDACTED_NIK]",
		"akun 6543212345671234":         "[REDACTED_FINANCIAL_ID]",
		"alamat Jalan Merdeka 10":       "[REDACTED_ADDRESS]",
	} {
		if got := redact(input); !strings.Contains(got, expected) {
			t.Errorf("redact(%q) = %q, missing %s", input, got, expected)
		}
	}
}

func TestWebhookResponseShapes(t *testing.T) {
	for _, body := range []string{"", "null", "{}", `{"choices":[]}`} {
		if text, err := responseBody([]byte(body)); text != "" || err != nil {
			t.Errorf("%q returned %q and %v", body, text, err)
		}
	}
	for _, body := range []string{`"reply"`, `{"text":"reply"}`, `{"reply":"reply"}`,
		`{"message":"reply"}`, `{"response":"reply"}`, `{"content":"reply"}`, `{"choices":[{"text":"reply"}]}`} {
		if text, err := responseBody([]byte(body)); text != "reply" || err != nil {
			t.Errorf("%q returned %q and %v", body, text, err)
		}
	}
}

func TestBackendDoesNotRetryHTTPFailure(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(status)
			}))
			defer server.Close()
			client := newBackend(server.URL, "test-token", "hermes", "", time.Second)
			if _, err := client.send(t.Context(), payload{}); err == nil {
				t.Fatal("expected an HTTP error")
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("got %d requests; want exactly one", got)
			}
		})
	}
}

func TestBackendCircuitIgnoresRejectedRequests(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			requests := 0
			backend := newBackend("https://example.invalid", "test-token", "hermes", "", time.Second)
			backend.client.Transport = testTransportFunc(func(*http.Request) (*http.Response, error) {
				requests++
				return &http.Response{StatusCode: status, Body: http.NoBody}, nil
			})
			for range 6 {
				if _, err := backend.send(t.Context(), payload{}); err == nil {
					t.Fatal("expected an HTTP error")
				}
			}
			want := 6
			if status >= 500 {
				want = 5
			}
			if requests != want {
				t.Fatalf("got %d requests, want %d", requests, want)
			}
		})
	}
}

func TestBackendRejectsUnsupportedResponsesEndpoint(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/responses/"} {
		if err := validateBackendURL("https://example.invalid"+path, false); err == nil {
			t.Fatalf("accepted unsupported endpoint %s", path)
		}
	}
	if err := validateBackendURL("https://example.invalid/webhook?next=/v1/responses", false); err != nil {
		t.Fatal(err)
	}
}

type testTransportFunc func(*http.Request) (*http.Response, error)

func (f testTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestBackendRetriesOnlyBeforeConnection(t *testing.T) {
	for _, test := range []struct {
		name      string
		connected bool
		attempts  int
	}{
		{"dial fails before connection", false, 3},
		{"connection was handed to transport", true, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempts := 0
			backend := newBackend("https://example.invalid", "test-token", "hermes", "", time.Second)
			backend.client.Transport = testTransportFunc(func(r *http.Request) (*http.Response, error) {
				attempts++
				if test.connected {
					httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{})
				}
				return nil, &net.OpError{Op: "dial", Err: errors.New("test failure")}
			})
			if _, err := backend.send(t.Context(), payload{}); err == nil || attempts != test.attempts {
				t.Fatalf("got %d attempts and %v; want %d attempts and an error", attempts, err, test.attempts)
			}
		})
	}
}
