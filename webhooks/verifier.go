// Package webhooks verifies the three signature families Payzum sends.
//
// They are NOT interchangeable, and confusing them is the most expensive
// mistake you can make with this API — 20 of the 21 Payzum cart plugins read
// `x-payzum-signature` (the mass-payout header) for a payment IPN. The
// signature never verifies, deliveries 401, the gateway retries five times and
// dead-letters, and the order is silently never fulfilled.
//
//	payment IPN       HMAC-SHA-512  x-nowpayments-sig    key-sorted JSON
//	CoinPayments IPN  HMAC-SHA-512  HMAC                 form-urlencoded
//	mass payout       HMAC-SHA-256  X-Payzum-Signature   JSON, not sorted
//
// Header names are fixed and owned by this package. They are deliberately not
// parameters: a setting is an invitation to fill it with the wrong value, which
// is precisely how the plugins went wrong.
package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/payzum-dev/payzum-go/internal/jsonx"
)

// IPNEventTypes are the five event types the payment IPN emits — five, not two. An integration
// that handles only paid/expired silently discards the three others, including
// the two that matter for security.
//
// There is deliberately no `invoice.partial` and no cancellation event: the
// gateway sends no IPN for those — they are only observable by polling.
var IPNEventTypes = []string{
	"invoice.paid",
	"invoice.expired",
	"late_deposit_received",
	"wrong_token_received",
	"suspicious_token_received",
}

const (
	headerPaymentIPN   = "x-nowpayments-sig"
	headerMassPayout   = "x-payzum-signature"
	headerCoinPayments = "hmac"
	headerEventID      = "x-payzum-event-id"

	defaultReplayWindow = 600 * time.Second
)

// Failure reasons, stable across SDKs so callers can map them to HTTP codes.
const (
	ReasonMissingHeader    = "missing_header"
	ReasonBadSignature     = "bad_signature"
	ReasonStaleEvent       = "stale_event"
	ReasonMalformedPayload = "malformed_payload"
)

// Error is a verification failure.
//
// Verification returns an error and never a bool: a bool can be ignored by
// accident, and that is exactly how an unsigned callback ends up fulfilling an
// order.
type Error struct {
	Reason  string
	Message string
}

func (e *Error) Error() string {
	return "payzum webhook signature: " + e.Reason + ": " + e.Message
}

// Verifier holds the signing secret and the replay window.
type Verifier struct {
	secret       string
	replayWindow time.Duration
}

// New builds a verifier with the documented 10-minute replay window.
func New(secret string) (*Verifier, error) {
	return NewWithWindow(secret, defaultReplayWindow)
}

// NewWithWindow builds a verifier with a custom replay window.
func NewWithWindow(secret string, replayWindow time.Duration) (*Verifier, error) {
	if secret == "" {
		return nil, &Error{
			Reason:  ReasonMalformedPayload,
			Message: "webhook secret is empty; it is shown once, at merchant creation or rotation",
		}
	}

	if replayWindow <= 0 {
		// Silently substituting the default would leave a caller who computed a
		// window believing a value that is not in force.
		return nil, &Error{
			Reason:  ReasonMalformedPayload,
			Message: "replay window must be positive; use New for the default 600s",
		}
	}

	return &Verifier{secret: secret, replayWindow: replayWindow}, nil
}

// VerifyPaymentIPN verifies a payment IPN and returns its decoded payload.
//
// rawBody must be the bytes exactly as received, before any parsing. now is
// optional and exists so tests never touch the clock.
func (v *Verifier) VerifyPaymentIPN(rawBody []byte, headers http.Header, now ...time.Time) (map[string]any, error) {
	if err := v.assertSignature(rawBody, headers, headerPaymentIPN, "sha512"); err != nil {
		return nil, err
	}

	payload, err := jsonx.DecodeLossless(rawBody)
	if err != nil {
		return nil, &Error{Reason: ReasonMalformedPayload, Message: err.Error()}
	}

	if err := v.assertFresh(payload["event_at"], now...); err != nil {
		return nil, err
	}

	if err := assertEventIDHeaderMatches(headers, payload, "event_id"); err != nil {
		return nil, err
	}

	return payload, nil
}

// VerifyMassPayout verifies a mass-payout webhook and returns its payload.
func (v *Verifier) VerifyMassPayout(rawBody []byte, headers http.Header, now ...time.Time) (map[string]any, error) {
	if err := v.assertSignature(rawBody, headers, headerMassPayout, "sha256"); err != nil {
		return nil, err
	}

	payload, err := jsonx.DecodeLossless(rawBody)
	if err != nil {
		return nil, &Error{Reason: ReasonMalformedPayload, Message: err.Error()}
	}

	if err := v.assertFresh(payload["eventAt"], now...); err != nil {
		return nil, err
	}

	if err := assertEventIDHeaderMatches(headers, payload, "eventId"); err != nil {
		return nil, err
	}

	return payload, nil
}

// assertEventIDHeaderMatches rejects a delivery whose unsigned event-id header
// disagrees with the id signed inside the body.
//
// The header is only an optimisation. If it disagrees, this is not the delivery
// that was signed, and deduplicating on the header would let a captured body be
// replayed with a fresh id inside the replay window. An absent header is fine:
// the signed id is still authoritative.
func assertEventIDHeaderMatches(headers http.Header, payload map[string]any, field string) error {
	headerID := headerValue(headers, headerEventID)
	if headerID == "" {
		return nil
	}

	signedID, _ := payload[field].(string)
	if signedID == "" || !hmac.Equal([]byte(signedID), []byte(headerID)) {
		return &Error{
			Reason:  ReasonBadSignature,
			Message: "x-payzum-event-id does not match the signed " + field,
		}
	}

	return nil
}

// VerifyCoinPaymentsIPN verifies a CoinPayments-shaped IPN and returns its form
// fields.
//
// There is no freshness check here because the CoinPayments payload carries no
// timestamp — a replay window is simply not possible. Deduplicating on `ipn_id`
// is the only defence available, and it is the caller's job.
func (v *Verifier) VerifyCoinPaymentsIPN(rawBody []byte, headers http.Header) (map[string]string, error) {
	if err := v.assertSignature(rawBody, headers, headerCoinPayments, "sha512"); err != nil {
		return nil, err
	}

	values, err := url.ParseQuery(string(rawBody))
	if err != nil {
		return nil, &Error{Reason: ReasonMalformedPayload, Message: "body is not form-urlencoded"}
	}

	fields := make(map[string]string, len(values))
	for key := range values {
		fields[key] = values.Get(key)
	}

	return fields, nil
}

// EventID returns the deduplication id from the header.
//
// Deprecated: the header is NOT covered by the signature, so a captured body can
// be replayed with a fresh id. Deduplicate on EventIDFromPayload, which reads the
// signed value. This accessor remains for the parse-and-compare convenience.
func (v *Verifier) EventID(headers http.Header) string {
	return headerValue(headers, headerEventID)
}

// EventIDFromPayload returns the signed deduplication id from a verified
// payload.
//
// The payment IPN signs `event_id`; a mass payout signs `eventId`; a
// CoinPayments IPN signs `ipn_id`. Retries reuse the value, so a second
// delivery with the same id must be a no-op rather than a second fulfilment —
// and because it is inside the signed body, an attacker cannot forge a new one
// from a captured delivery.
func EventIDFromPayload(payload map[string]any) string {
	for _, key := range []string{"event_id", "eventId", "ipn_id"} {
		if id, ok := payload[key].(string); ok && id != "" {
			return id
		}
	}
	return ""
}

// IsIPNEventType reports whether the event is one of the five documented types.
// A future value returns false rather than panicking, so an integration can log
// it and still answer 200.
func IsIPNEventType(event string) bool {
	for _, known := range IPNEventTypes {
		if known == event {
			return true
		}
	}
	return false
}

func (v *Verifier) assertSignature(rawBody []byte, headers http.Header, headerName, algorithm string) error {
	provided := headerValue(headers, headerName)

	if provided == "" {
		return &Error{
			Reason: ReasonMissingHeader,
			Message: fmt.Sprintf(
				`missing %q header; if you are seeing "x-payzum-signature" instead, that is the mass-payout header and this is a different webhook family`,
				headerName,
			),
		}
	}

	expected, err := v.mac(rawBody, algorithm)
	if err != nil {
		return err
	}

	given := strings.ToLower(strings.TrimSpace(provided))

	// Hex is case-insensitive, so normalise before comparing. Compare the
	// lengths first: hmac.Equal on differing lengths leaks nothing but the check
	// keeps the intent explicit and mirrors the byte-wise compare every other
	// SDK does.
	if len(given) != len(expected)*2 {
		return &Error{
			Reason:  ReasonBadSignature,
			Message: "webhook signature has the wrong length",
		}
	}

	decoded, err := hex.DecodeString(given)
	if err != nil {
		return &Error{Reason: ReasonBadSignature, Message: "webhook signature is not hexadecimal"}
	}

	if !hmac.Equal(expected, decoded) {
		return &Error{
			Reason: ReasonBadSignature,
			Message: "signature does not match; verify against the RAW request bytes before parsing the JSON — " +
				"re-serialising reorders keys and breaks it",
		}
	}

	return nil
}

// mac computes the expected HMAC. hash.Hash.Write never returns an error, so
// there is nothing to check on it.
func (v *Verifier) mac(rawBody []byte, algorithm string) ([]byte, error) {
	var newHash func() hash.Hash
	switch algorithm {
	case "sha512":
		newHash = sha512.New
	case "sha256":
		newHash = sha256.New
	default:
		return nil, &Error{Reason: ReasonBadSignature, Message: "unsupported algorithm"}
	}

	mac := hmac.New(newHash, []byte(v.secret))
	mac.Write(rawBody)
	return mac.Sum(nil), nil
}

func (v *Verifier) assertFresh(rawTimestamp any, now ...time.Time) error {
	text, ok := rawTimestamp.(string)
	if !ok || text == "" {
		// A signed payload without a timestamp cannot be replayed-protected, so
		// it is rejected rather than trusted.
		return &Error{
			Reason:  ReasonMalformedPayload,
			Message: "signed payload carries no usable timestamp, so replay cannot be ruled out",
		}
	}

	seconds, err := strconv.ParseInt(text, 10, 64)
	if err != nil || seconds < 0 {
		return &Error{Reason: ReasonMalformedPayload, Message: "event timestamp is not a unix second"}
	}

	current := time.Now()
	if len(now) > 0 {
		current = now[0]
	}

	// Compare in seconds, and never multiply an arbitrary int64 into a
	// time.Duration: min-int64 overflows into a negative duration and would pass
	// the check as "fresh".
	windowSeconds := int64(v.replayWindow / time.Second)
	delta := current.Unix() - seconds
	if delta < 0 {
		delta = -delta
	}

	// Guard both directions: a far-future timestamp is clock skew or a forged
	// replay, and neither should be accepted.
	if delta > windowSeconds {
		return &Error{
			Reason: ReasonStaleEvent,
			Message: fmt.Sprintf(
				"event timestamp %d is outside the %s window around %d; the signature is valid — this is a replay guard",
				seconds, v.replayWindow, current.Unix(),
			),
		}
	}

	return nil
}

// headerValue looks a header up case-insensitively and accepts the CGI form
// (HTTP_X_NOWPAYMENTS_SIG). Frameworks normalise header casing differently —
// Go canonicalises, $_SERVER upper-cases, some proxies lower-case — and matching
// case-sensitively would work in development and fail in production.
func headerValue(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}

	if value := headers.Get(name); value != "" {
		return value
	}

	want := strings.ToLower(name)
	for key, values := range headers {
		normalised := strings.ToLower(strings.ReplaceAll(key, "_", "-"))
		if normalised == want || normalised == "http-"+want {
			if len(values) == 0 {
				return ""
			}
			return values[0]
		}
	}

	return ""
}
