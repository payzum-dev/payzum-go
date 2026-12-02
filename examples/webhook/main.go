// Command webhook is a minimal, runnable Payzum webhook receiver.
//
// It exists so the SDK can be exercised end to end over real HTTP: the
// conformance harness POSTs genuinely signed deliveries at it and asserts what
// the handler decided.
//
//	PAYZUM_WEBHOOK_SECRET=… go run ./examples/webhook
//	curl -X POST https://localhost:8443/__deliver-ipn \
//	  -d '{"url":"http://localhost:18099/webhooks/payzum","scheme":"payment_ipn"}'
package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/payzum-dev/payzum-go"
	"github.com/payzum-dev/payzum-go/webhooks"
)

// maxWebhookBytes caps an unauthenticated body before it is read. Real
// deliveries are a few kilobytes; anything larger is an attack, not a payment.
const maxWebhookBytes = 1 << 20

type decision struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
	Status   string `json:"status,omitempty"`
	EventID  string `json:"eventId,omitempty"`
	Amount   string `json:"amount,omitempty"`
}

// receiver holds the verifier and the in-memory dedup set. A real integration
// keeps the set in its database, keyed on the signed event id.
type receiver struct {
	verifier *webhooks.Verifier

	mu   sync.Mutex
	seen map[string]bool
	last decision
}

func main() {
	// Never fall back to a published test secret: that would verify attacker
	// forged deliveries while looking healthy.
	secret := os.Getenv("PAYZUM_WEBHOOK_SECRET")
	if secret == "" {
		log.Fatal("PAYZUM_WEBHOOK_SECRET is required; do not ship a default secret")
	}

	verifier, err := webhooks.New(secret)
	if err != nil {
		log.Fatal(err)
	}

	rcv := &receiver{verifier: verifier, seen: map[string]bool{}}

	mux := http.NewServeMux()
	mux.HandleFunc("/webhooks/payzum", rcv.handleWebhook)
	// Control endpoint the harness reads to see what the handler decided.
	mux.HandleFunc("/last", rcv.handleLast)

	// Loopback by default: the example has no auth on /last.
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1:18099"
	}

	// Explicit timeouts: the default server has none, so a client that trickles
	// headers or a body could hold a connection (and a goroutine) forever.
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	log.Printf("webhook receiver on http://%s/webhooks/payzum", addr) //nolint:gosec // G706: addr is operator config, not request data
	log.Fatal(server.ListenAndServe())
}

func (rcv *receiver) handleWebhook(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	payload, err := rcv.verifier.VerifyPaymentIPN(raw, r.Header)
	if err != nil {
		rcv.reject(w, err)
		return
	}

	// Deduplicate on the SIGNED id, never on the header: the header is not
	// covered by the signature, so a captured body could otherwise be replayed
	// with a fresh id.
	eventID := webhooks.EventIDFromPayload(payload)
	if !rcv.claim(eventID) {
		// Retries reuse the event id: acknowledge, do not fulfil twice.
		rcv.respond(w, http.StatusOK, decision{Accepted: true, Reason: "duplicate", EventID: eventID})
		return
	}

	status, _ := payload["payment_status"].(string)
	amount, _ := payload["price_amount"].(string)

	canonical, err := payzum.FromMerchant(status)
	if err != nil {
		// Not processed, so it must not count as seen, and a non-2xx makes the
		// gateway retry instead of the delivery being silently dropped.
		rcv.release(eventID)
		rcv.respond(w, http.StatusUnprocessableEntity, decision{Reason: "unknown_status", Status: status, EventID: eventID})
		return
	}

	if canonical.IsPaid() {
		// Fulfil here. Never from the buyer's browser return.
		log.Printf("paid: event %s amount %s", eventID, amount) //nolint:gosec // G706: values come from a verified, signed payload
	}

	rcv.respond(w, http.StatusOK, decision{Accepted: true, Status: string(canonical), EventID: eventID, Amount: amount})
}

// reject maps a verification failure to a status: a malformed body is the
// sender's bug (400), anything else is an authentication failure (401).
func (rcv *receiver) reject(w http.ResponseWriter, err error) {
	reason := "bad_request"
	status := http.StatusBadRequest

	var signatureErr *webhooks.Error
	if errors.As(err, &signatureErr) {
		reason = signatureErr.Reason
		if signatureErr.Reason != webhooks.ReasonMalformedPayload {
			status = http.StatusUnauthorized
		}
	}

	rcv.mu.Lock()
	rcv.last = decision{Reason: reason}
	rcv.mu.Unlock()

	http.Error(w, reason, status)
}

// claim records the id and reports whether this is its first delivery. A
// payload without an id cannot be deduplicated, so it is always processed.
func (rcv *receiver) claim(eventID string) bool {
	if eventID == "" {
		return true
	}

	rcv.mu.Lock()
	defer rcv.mu.Unlock()

	if rcv.seen[eventID] {
		return false
	}
	rcv.seen[eventID] = true
	return true
}

func (rcv *receiver) release(eventID string) {
	rcv.mu.Lock()
	defer rcv.mu.Unlock()
	delete(rcv.seen, eventID)
}

func (rcv *receiver) handleLast(w http.ResponseWriter, _ *http.Request) {
	rcv.mu.Lock()
	last := rcv.last
	rcv.mu.Unlock()

	writeJSON(w, http.StatusOK, last)
}

func (rcv *receiver) respond(w http.ResponseWriter, status int, value decision) {
	rcv.mu.Lock()
	rcv.last = value
	rcv.mu.Unlock()

	writeJSON(w, status, value)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		// The status line is already sent; all that is left is to record why
		// the client got a truncated body.
		log.Printf("write response: %v", err)
	}
}
