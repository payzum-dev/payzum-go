package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type corpus struct {
	Secret              string `json:"secret"`
	ReplayWindowSeconds int    `json:"replay_window_seconds"`
	Schemes             map[string]struct {
		Cases []struct {
			Name      string `json:"name"`
			Body      string `json:"body"`
			Signature string `json:"signature"`
			Valid     bool   `json:"valid"`
		} `json:"cases"`
		ReplayCases []struct {
			Name      string `json:"name"`
			Body      string `json:"body"`
			Signature string `json:"signature"`
			Now       int64  `json:"now"`
			Accept    bool   `json:"accept"`
		} `json:"replay_cases"`
	} `json:"schemes"`
}

// testHelper is satisfied by both *testing.T and *testing.F, so the corpus
// loader works from a fuzz target as well.
type testHelper interface {
	Helper()
	Fatalf(format string, args ...any)
}

func loadCorpus(t testHelper) corpus {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "testdata", "webhook-signatures.json"))
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}

	var loaded corpus
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatalf("parse corpus: %v", err)
	}

	return loaded
}

func headersWith(name, signature string) http.Header {
	return http.Header{name: {signature}}
}

func TestVectorCorpus(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := NewWithWindow(loaded.Secret, time.Duration(loaded.ReplayWindowSeconds)*time.Second)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	now := time.Unix(1788000000, 0)

	schemes := map[string]struct {
		header  string
		verify  func([]byte, http.Header, ...time.Time) error
		hasTime bool
	}{
		"payment_ipn": {"x-nowpayments-sig", func(body []byte, h http.Header, ts ...time.Time) error {
			_, err := verifier.VerifyPaymentIPN(body, h, ts...)
			return err
		}, true},
		"mass_payout": {"X-Payzum-Signature", func(body []byte, h http.Header, ts ...time.Time) error {
			_, err := verifier.VerifyMassPayout(body, h, ts...)
			return err
		}, true},
		"coinpayments_ipn": {"HMAC", func(body []byte, h http.Header, _ ...time.Time) error {
			_, err := verifier.VerifyCoinPaymentsIPN(body, h)
			return err
		}, false},
	}

	for name, spec := range schemes {
		scheme, ok := loaded.Schemes[name]
		if !ok {
			t.Fatalf("corpus is missing scheme %s", name)
		}

		for _, tc := range scheme.Cases {
			t.Run(name+"/"+tc.Name, func(t *testing.T) {
				var err error
				if spec.hasTime {
					err = spec.verify([]byte(tc.Body), headersWith(spec.header, tc.Signature), now)
				} else {
					err = spec.verify([]byte(tc.Body), headersWith(spec.header, tc.Signature))
				}

				if (err == nil) != tc.Valid {
					t.Fatalf("valid=%v but error=%v", tc.Valid, err)
				}
			})
		}

		for _, tc := range scheme.ReplayCases {
			t.Run(name+"/replay/"+tc.Name, func(t *testing.T) {
				var err error
				if spec.hasTime {
					err = spec.verify([]byte(tc.Body), headersWith(spec.header, tc.Signature), time.Unix(tc.Now, 0))
				} else {
					err = spec.verify([]byte(tc.Body), headersWith(spec.header, tc.Signature))
				}

				if (err == nil) != tc.Accept {
					t.Fatalf("accept=%v but error=%v", tc.Accept, err)
				}
			})
		}
	}
}

func TestFixtureMatchesUpstream(t *testing.T) {
	local, err := os.ReadFile(filepath.Join("..", "testdata", "webhook-signatures.json"))
	if err != nil {
		t.Fatalf("read local fixture: %v", err)
	}

	upstreamPath := filepath.Join("..", "..", "payzum-openapi", "vectors", "webhook-signatures.json")
	upstream, err := os.ReadFile(upstreamPath)
	if err != nil {
		t.Skipf("payzum-openapi is not checked out next to this repo: %v", err)
	}

	localHash := sha256.Sum256(local)
	upstreamHash := sha256.Sum256(upstream)

	if hex.EncodeToString(localHash[:]) != hex.EncodeToString(upstreamHash[:]) {
		t.Fatal("testdata/webhook-signatures.json is stale — refresh it from payzum-openapi")
	}
}

func TestCrossSchemeConfusion(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := New(loaded.Secret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	valid := loaded.Schemes["payment_ipn"].Cases[0]

	// The mass-payout header must not satisfy a payment IPN.
	_, err = verifier.VerifyPaymentIPN([]byte(valid.Body), headersWith("X-Payzum-Signature", valid.Signature), time.Unix(1788000000, 0))
	var signatureErr *Error
	if err == nil || !asSignatureError(err, &signatureErr) || signatureErr.Reason != ReasonMissingHeader {
		t.Fatalf("mass-payout header must be rejected as missing_header, got %v", err)
	}

	// A SHA-256 signature must not satisfy the SHA-512 verifier.
	massPayout := loaded.Schemes["mass_payout"].Cases[0]
	_, err = verifier.VerifyPaymentIPN([]byte(massPayout.Body), headersWith("x-nowpayments-sig", massPayout.Signature), time.Unix(1788000000, 0))
	if err == nil {
		t.Fatal("a SHA-256 signature must not verify as a SHA-512 payment IPN")
	}
}

func TestHeaderVariants(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := New(loaded.Secret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	valid := loaded.Schemes["payment_ipn"].Cases[0]
	now := time.Unix(1788000000, 0)

	for _, name := range []string{"X-NowPayments-Sig", "x-nowpayments-sig", "HTTP_X_NOWPAYMENTS_SIG"} {
		if _, err := verifier.VerifyPaymentIPN([]byte(valid.Body), headersWith(name, valid.Signature), now); err != nil {
			t.Fatalf("variant %q must be accepted: %v", name, err)
		}
	}

	if got := verifier.EventID(headersWith("X-Payzum-Event-Id", "ipn_abc")); got != "ipn_abc" {
		t.Fatalf("EventID = %q", got)
	}

	if len(IPNEventTypes) != 5 || !IsIPNEventType("wrong_token_received") || IsIPNEventType("invoice.partial") {
		t.Fatalf("the five event types must be typed, including the security ones: %v", IPNEventTypes)
	}
}

func TestEmptySecretRejected(t *testing.T) {
	if _, err := New(""); err == nil {
		t.Fatal("an empty secret must be rejected at construction")
	}
}

func TestStaleAndFutureTimestamps(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := New(loaded.Secret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	valid := loaded.Schemes["payment_ipn"].Cases[0]

	_, err = verifier.VerifyPaymentIPN([]byte(valid.Body), headersWith("x-nowpayments-sig", valid.Signature), time.Unix(1788000000+700, 0))
	if err == nil {
		t.Fatal("a stale event must be rejected")
	}

	_, err = verifier.VerifyPaymentIPN([]byte(valid.Body), headersWith("x-nowpayments-sig", valid.Signature), time.Unix(1788000000-700, 0))
	if err == nil {
		t.Fatal("a far-future event must be rejected")
	}
}

func asSignatureError(err error, target **Error) bool {
	return errors.As(err, target)
}

func FuzzVerifyPaymentIPN(f *testing.F) {
	loaded := loadCorpus(f)
	verifier, _ := New(loaded.Secret)
	valid := loaded.Schemes["payment_ipn"].Cases[0]

	f.Add(valid.Body, valid.Signature)
	f.Add("", "")

	f.Fuzz(func(_ *testing.T, body, signature string) {
		// Must never panic, whatever the callback body turns out to be.
		_, _ = verifier.VerifyPaymentIPN([]byte(body), headersWith("x-nowpayments-sig", signature), time.Unix(1788000000, 0))
	})
}

func TestWindowMustBePositive(t *testing.T) {
	if _, err := NewWithWindow("secret", 0); err == nil {
		t.Fatal("a zero window must be rejected instead of silently defaulting")
	}
}

func TestMissingAndMalformedTimestamps(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := New(loaded.Secret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	sign := func(body string) http.Header {
		mac := hmac.New(sha512.New, []byte(loaded.Secret))
		mac.Write([]byte(body))
		return headersWith("x-nowpayments-sig", hex.EncodeToString(mac.Sum(nil)))
	}

	cases := []struct {
		body string
	}{
		{`{"payment_status":"finished"}`},
		{`{"payment_status":"finished","event_at":"soon"}`},
		{`{"payment_status":"finished","event_at":-1}`},
	}

	for _, tc := range cases {
		_, err := verifier.VerifyPaymentIPN([]byte(tc.body), sign(tc.body), time.Now())
		var signatureErr *Error
		if !errors.As(err, &signatureErr) || signatureErr.Reason != ReasonMalformedPayload {
			t.Fatalf("%s must be rejected as malformed_payload, got %v", tc.body, err)
		}
	}
}

func TestBadSignatureReason(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := New(loaded.Secret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	valid := loaded.Schemes["payment_ipn"].Cases[0]
	_, err = verifier.VerifyPaymentIPN([]byte(valid.Body), headersWith("x-nowpayments-sig", strings.Repeat("0", 128)), time.Unix(1788000000, 0))

	var signatureErr *Error
	if !errors.As(err, &signatureErr) || signatureErr.Reason != ReasonBadSignature {
		t.Fatalf("a wrong signature must be bad_signature, got %v", err)
	}
}

func TestEventIDFromPayload(t *testing.T) {
	if got := EventIDFromPayload(map[string]any{"event_id": "ipn_a"}); got != "ipn_a" {
		t.Fatalf("event_id = %q", got)
	}
	if got := EventIDFromPayload(map[string]any{"eventId": "mpe_a"}); got != "mpe_a" {
		t.Fatalf("eventId = %q", got)
	}
	if got := EventIDFromPayload(map[string]any{"ipn_id": "cp_a"}); got != "cp_a" {
		t.Fatalf("ipn_id = %q", got)
	}
	if got := EventIDFromPayload(map[string]any{}); got != "" {
		t.Fatalf("empty payload = %q", got)
	}
}

func TestMultiValueHeaderUsesTheFirst(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := New(loaded.Secret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	valid := loaded.Schemes["payment_ipn"].Cases[0]
	headers := http.Header{}
	headers.Add("x-nowpayments-sig", valid.Signature)
	headers.Add("x-nowpayments-sig", "deadbeef")

	if _, err := verifier.VerifyPaymentIPN([]byte(valid.Body), headers, time.Unix(1788000000, 0)); err != nil {
		t.Fatalf("the first value must be used: %v", err)
	}
}

func TestMassPayoutRequiresItsOwnHeader(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := New(loaded.Secret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	valid := loaded.Schemes["mass_payout"].Cases[0]
	_, err = verifier.VerifyMassPayout([]byte(valid.Body), headersWith("x-nowpayments-sig", valid.Signature), time.Unix(1788000000, 0))

	var signatureErr *Error
	if !errors.As(err, &signatureErr) || signatureErr.Reason != ReasonMissingHeader {
		t.Fatalf("a payment header must not satisfy a mass payout, got %v", err)
	}
}

func TestUnsignedEventIDHeaderMustMatchTheSignedOne(t *testing.T) {
	loaded := loadCorpus(t)
	verifier, err := New(loaded.Secret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Unix(1788000000, 0)

	cases := []struct {
		scheme, sigHeader, signedID string
		verify                      func([]byte, http.Header) (map[string]any, error)
	}{
		{"payment_ipn", "x-nowpayments-sig", "pzie_9a8b7c6d5e4f3a2b1c0d9e8f", func(b []byte, h http.Header) (map[string]any, error) {
			return verifier.VerifyPaymentIPN(b, h, now)
		}},
		{"mass_payout", "X-Payzum-Signature", "pzwe_2b3c4d5e6f7a8b9c0d1e2f3a", func(b []byte, h http.Header) (map[string]any, error) {
			return verifier.VerifyMassPayout(b, h, now)
		}},
	}

	for _, tc := range cases {
		valid := loaded.Schemes[tc.scheme].Cases[0]

		matching := http.Header{tc.sigHeader: {valid.Signature}, "X-Payzum-Event-Id": {tc.signedID}}
		payload, err := tc.verify([]byte(valid.Body), matching)
		if err != nil {
			t.Fatalf("%s: a header equal to the signed id must verify: %v", tc.scheme, err)
		}
		if got := EventIDFromPayload(payload); got != tc.signedID {
			t.Fatalf("%s: signed id = %q", tc.scheme, got)
		}

		forged := http.Header{tc.sigHeader: {valid.Signature}, "X-Payzum-Event-Id": {"pzie_forged"}}
		_, err = tc.verify([]byte(valid.Body), forged)
		var signatureErr *Error
		if !errors.As(err, &signatureErr) || signatureErr.Reason != ReasonBadSignature {
			t.Fatalf("%s: a header that disagrees with the signed id must be rejected, got %v", tc.scheme, err)
		}
	}
}
