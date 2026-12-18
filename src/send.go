package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
)

const sendTimeout = 7 * time.Second

var errSendBusy = errors.New("WhatsApp send slot is busy")

type sendRequest struct {
	To   string `json:"to"`
	Text string `json:"text"`
}

type sendResult struct {
	MessageID string `json:"message_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

type sendRecord struct {
	payload [sha256.Size]byte
	expires time.Time
	result  sendResult
	status  int
}

type sendHandler struct {
	auth    [sha256.Size]byte
	allowed map[string]struct{}
	ready   func() bool
	send    func(context.Context, string, string) (string, error)
	mu      sync.Mutex
	records map[string]sendRecord
}

func newSendHandler(token string, allowed map[string]struct{}, ready func() bool,
	send func(context.Context, string, string) (string, error),
) *sendHandler {
	return &sendHandler{auth: sha256.Sum256([]byte("Bearer " + token)), allowed: allowed,
		ready: ready, send: send, records: make(map[string]sendRecord)}
}

func writeSendResult(w http.ResponseWriter, status int, result sendResult) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(result)
}

func (h *sendHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/send" {
		http.NotFound(w, r)
		return
	}
	auth := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	if subtle.ConstantTimeCompare(auth[:], h.auth[:]) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeSendResult(w, http.StatusUnauthorized, sendResult{Error: "unauthorized"})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeSendResult(w, http.StatusMethodNotAllowed, sendResult{Error: "method_not_allowed"})
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) == 0 || len(key) > 128 || strings.ContainsFunc(key, func(r rune) bool {
		return r < '!' || r > '~'
	}) {
		writeSendResult(w, http.StatusBadRequest, sendResult{Error: "invalid_idempotency_key"})
		return
	}

	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	body.DisallowUnknownFields()
	var request sendRequest
	if body.Decode(&request) != nil || body.Decode(new(json.RawMessage)) != io.EOF {
		writeSendResult(w, http.StatusBadRequest, sendResult{Error: "invalid_json"})
		return
	}
	phone := strings.TrimPrefix(request.To, "+")
	if !validPhone(phone) || strings.TrimSpace(request.Text) == "" || utf8.RuneCountInString(request.Text) > 4096 {
		writeSendResult(w, http.StatusBadRequest, sendResult{Error: "invalid_recipient_or_text"})
		return
	}
	if _, allowed := h.allowed[phone]; !allowed {
		writeSendResult(w, http.StatusForbidden, sendResult{Error: "recipient_not_allowed"})
		return
	}

	payload := sha256.Sum256([]byte(phone + "\x00" + request.Text))
	if status, result := h.reserve(key, payload); status != 0 {
		writeSendResult(w, status, result)
		return
	}

	// Keep the attempt alive if the HTTP caller disconnects and retries.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), sendTimeout)
	defer cancel()
	id, err := h.send(ctx, phone, request.Text)
	status, result := http.StatusOK, sendResult{MessageID: id}
	switch {
	case errors.Is(err, errSendBusy):
		status, result = http.StatusServiceUnavailable, sendResult{Error: "send_busy"}
	case err == whatsmeow.ErrNotLoggedIn:
		// Whatsmeow returns this directly before sending when there is no own JID.
		status, result = http.StatusServiceUnavailable, sendResult{Error: "whatsapp_not_ready"}
	case err != nil:
		status, result = http.StatusBadGateway, sendResult{Error: "delivery_unknown"}
	}
	h.mu.Lock()
	if status == http.StatusServiceUnavailable {
		delete(h.records, key)
	} else {
		h.records[key] = sendRecord{payload: payload, expires: time.Now().Add(24 * time.Hour), status: status, result: result}
	}
	h.mu.Unlock()
	writeSendResult(w, status, result)
}

func (h *sendHandler) reserve(key string, payload [sha256.Size]byte) (int, sendResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if previous, exists := h.records[key]; exists && (previous.status == 0 || previous.expires.After(now)) {
		if previous.payload != payload {
			return http.StatusConflict, sendResult{Error: "idempotency_key_conflict"}
		}
		if previous.status == 0 {
			return http.StatusConflict, sendResult{Error: "send_in_progress"}
		}
		return previous.status, previous.result
	}
	if !h.ready() {
		return http.StatusServiceUnavailable, sendResult{Error: "whatsapp_not_ready"}
	}
	for existingKey, record := range h.records {
		if record.status != 0 && !record.expires.After(now) {
			delete(h.records, existingKey)
		}
	}
	if len(h.records) >= 4096 {
		return http.StatusServiceUnavailable, sendResult{Error: "idempotency_capacity_reached"}
	}
	h.records[key] = sendRecord{payload: payload}
	return 0, sendResult{}
}

func validSendToken(token string) bool {
	return token != "" && !strings.ContainsFunc(token, unicode.IsSpace)
}
