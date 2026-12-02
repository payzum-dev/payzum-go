package payzum

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRates(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(200, `{"estimated_amount":"1","below_minimum":false}`),
		jsonResponse(200, `{"min_amount":"2","min_amount_usd":"2"}`),
	}}
	client := testClient(t, transport)

	estimate, err := client.Rates().Estimate(context.Background(), "49.99", "usd", "usdcmatic")
	if err != nil {
		t.Fatalf("Estimate: %v", err)
	}
	if estimate["estimated_amount"] != "1" {
		t.Fatalf("estimate = %#v", estimate)
	}

	minimum, err := client.Rates().MinAmount(context.Background(), "usd", "usdcmatic")
	if err != nil {
		t.Fatalf("MinAmount: %v", err)
	}
	if minimum["min_amount"] != "2" {
		t.Fatalf("minimum = %#v", minimum)
	}

	if _, err := client.Rates().Estimate(context.Background(), "NaN", "usd", "usdcmatic"); err == nil {
		t.Fatal("a non-decimal amount must be rejected before it reaches the query string")
	}
	if _, err := client.Rates().MinAmount(context.Background(), "", "usdcmatic"); err == nil {
		t.Fatal("a missing currency must be rejected")
	}
	if transport.calls[0].header.Get("x-api-key") != "" {
		t.Fatal("rates are public and must not send the API key")
	}
}

func TestCurrenciesFindAndOnChain(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(200, `{"currencies":[],"currencies_detailed":[
			{"code":"usdcmatic","symbol":"usdc","chain":"matic","standard":"erc20","min_amount_usd":"2","decimals":"6"},
			{"code":"usdcbase","symbol":"usdc","chain":"base","standard":"erc20","min_amount_usd":"2","decimals":"6"}
		]}`),
	}}
	client := testClient(t, transport)

	found, ok, err := client.Currencies().Find(context.Background(), "usdcbase")
	if err != nil || !ok || found.Network != "base" || found.Symbol != "usdc" || found.MinAmountUSD != "2" {
		t.Fatalf("Find = %#v, %v, %v", found, ok, err)
	}

	missing, ok, err := client.Currencies().Find(context.Background(), "nope")
	if err != nil || ok || missing.Code != "" {
		t.Fatalf("missing = %#v, %v, %v", missing, ok, err)
	}

	onChain, err := client.Currencies().OnChain(context.Background(), "matic")
	if err != nil || len(onChain) != 1 {
		t.Fatalf("OnChain = %#v, %v", onChain, err)
	}

	client.Currencies().Invalidate()
	if _, err := client.Currencies().List(context.Background()); err != nil {
		t.Fatalf("List after Invalidate: %v", err)
	}
	if len(transport.calls) != 2 {
		t.Fatalf("Invalidate must force a refetch: %d calls", len(transport.calls))
	}
}

func TestCurrenciesCacheIsNotShared(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(200, `{"currencies_detailed":[{"code":"usdcmatic","chain":"matic"}]}`),
	}}
	client := testClient(t, transport)

	first, err := client.Currencies().List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	first[0].Network = "MUTATED"

	second, err := client.Currencies().List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if second[0].Network != "matic" {
		t.Fatalf("the cache was corrupted through the returned slice: %#v", second)
	}
}

// staticTransport always answers the same response and is safe for concurrent
// use, so a cache test can hammer it from many goroutines.
type staticTransport struct {
	mu       sync.Mutex
	response *Response
	requests int
}

func (s *staticTransport) Do(*http.Request) (*Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	return s.response, nil
}

func TestCurrenciesConcurrentAccess(t *testing.T) {
	transport := &staticTransport{response: jsonResponse(200, `{"currencies_detailed":[{"code":"usdcmatic","chain":"matic"}]}`)}
	client := testClient(t, transport)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := client.Currencies().List(context.Background())
			if err == nil && len(list) > 0 {
				list[0].Network = "local-copy"
			}
			_, _, _ = client.Currencies().Find(context.Background(), "usdcmatic")
		}()
	}
	wg.Wait()

	cached, err := client.Currencies().List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(cached) != 1 || cached[0].Network != "matic" {
		t.Fatalf("a caller mutated the shared cache: %#v", cached)
	}
}

func TestInvoiceStatus(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(200, `{"id":"pzi_aaaaaaaaaaaaaaaaaaaaaaaa","status":"overpaid","payAmount":"49.99","payCurrency":"usdcmatic","priceAmount":"49.99","amountReceived":"50.00","expiresAt":"2026-12-01T12:00:00Z"}`),
		jsonResponse(200, `{"status":"teleported"}`),
	}}
	client := testClient(t, transport)

	invoice, err := client.Invoices().Status(context.Background(), "pzi_aaaaaaaaaaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if invoice.Status != StatusFinished || invoice.PayAmount != "49.99" || invoice.AmountReceived != "50.00" {
		t.Fatalf("invoice = %#v", invoice)
	}
	if invoice.PayCurrency != "usdcmatic" || invoice.ID != "pzi_aaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("camelCase buyer fields were not mapped: %#v", invoice)
	}

	_, err = client.Invoices().Status(context.Background(), "pzi_aaaaaaaaaaaaaaaaaaaaaaaa")
	var unknown *UnknownStatusError
	if !errors.As(err, &unknown) || unknown.Surface != "buyer" || unknown.Body["status"] != "teleported" {
		t.Fatalf("an unknown buyer status must carry the body, got %#v", err)
	}

	for _, id := range []string{"", "pzi_short", "pzi_UPPERaaaaaaaaaaaaaaaaaaaa", "usdcmatic"} {
		if _, err := client.Invoices().Status(context.Background(), id); err == nil {
			t.Fatalf("%q must be rejected locally", id)
		}
	}
}

func TestAPIErrorMessageAndSlug(t *testing.T) {
	err := &APIError{StatusCode: 404, Code: "PAYMENT_NOT_FOUND", Known: CodePaymentNotFound, Message: "not found", LegacySlug: "not_found"}
	if err.Error() != "payzum: 404 PAYMENT_NOT_FOUND: not found" {
		t.Fatalf("Error() = %q", err.Error())
	}
	if err.IsRetryable() {
		t.Fatal("PAYMENT_NOT_FOUND is not retryable")
	}
	if !errors.Is(err, CodePaymentNotFound) {
		t.Fatal("errors.Is should match the typed code")
	}
	if errors.Is(err, CodeInternalError) {
		t.Fatal("errors.Is must not match a different code")
	}
}

func TestValidationErrorMessage(t *testing.T) {
	if got := (&ValidationError{Field: "limit", Message: "too big"}).Error(); got != "payzum: limit: too big" {
		t.Fatalf("Error() = %q", got)
	}
	if got := (&ValidationError{Message: "nope"}).Error(); got != "payzum: nope" {
		t.Fatalf("Error() = %q", got)
	}
}

func TestSandboxClient(t *testing.T) {
	client, err := NewSandbox(strings.Repeat("k", 64), WithTransport(&fakeTransport{}))
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	if client.BaseURL() != SandboxURL {
		t.Fatalf("base = %s", client.BaseURL())
	}
	if client.ConsistencyWindow() != 60*time.Second {
		t.Fatalf("consistency window = %s", client.ConsistencyWindow())
	}
}

func TestPaymentHelpers(t *testing.T) {
	payment := Payment{"payment_id": "pzi_x", "price_amount": "1.50", "pay_currency": nil}
	if payment.String("payment_id") != "pzi_x" {
		t.Fatal("String must read a field")
	}
	if payment.String("missing") != "" {
		t.Fatal("String must return empty for a missing field")
	}
	if !payment.IsNull("pay_currency") {
		t.Fatal("IsNull must distinguish a null draft field from a missing one")
	}
	if payment.Has("pay_currency") != true || payment.Has("missing") {
		t.Fatal("Has must report presence")
	}
	if _, ok := payment.Number("missing"); ok {
		t.Fatal("Number must report absence")
	}
}

func TestTransportHelpers(t *testing.T) {
	response := &Response{StatusCode: 201, Body: []byte(`{}`), Header: http.Header{"X-Payzum-Idempotent-Replay": {"true"}}}
	if !response.IsIdempotentReplay() {
		t.Fatal("the replay header must be read")
	}

	response = &Response{StatusCode: 429, Header: http.Header{"Retry-After": {"42"}}}
	seconds, ok := response.RetryAfter()
	if !ok || seconds != 42 {
		t.Fatalf("RetryAfter = %d, %v", seconds, ok)
	}

	response = &Response{StatusCode: 429, Header: http.Header{"Retry-After": {"soon"}}}
	if _, ok := response.RetryAfter(); ok {
		t.Fatal("a non-numeric Retry-After must be ignored")
	}

	var nilResponse *Response
	if _, ok := nilResponse.RetryAfter(); ok {
		t.Fatal("a nil response must not panic")
	}
}

func TestHTTPTransportDoesNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	for _, transport := range []*HTTPTransport{NewHTTPTransport(), {}} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, redirector.URL, nil)
		if err != nil {
			t.Fatal(err)
		}

		response, err := transport.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if response.StatusCode != http.StatusFound {
			t.Fatalf("a redirect must not be followed (zero value included), got %d", response.StatusCode)
		}
	}
}

func TestHTTPTransportRejectsHugeBodies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, 1<<20)
		for i := 0; i < 10; i++ {
			_, _ = w.Write(chunk)
		}
	}))
	defer server.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := NewHTTPTransport().Do(req); err == nil {
		t.Fatal("a response over the body cap must error instead of exhausting memory")
	}
}

func TestCreateRequiresFields(t *testing.T) {
	client := testClient(t, &fakeTransport{})

	if _, err := client.Payments().Create(context.Background(), CreatePaymentParams{PriceCurrency: "usd", PayCurrency: "all"}); err == nil {
		t.Fatal("a missing amount must be rejected")
	}
	if _, err := client.Payments().Create(context.Background(), CreatePaymentParams{PriceAmount: "1", PayCurrency: "all"}); err == nil {
		t.Fatal("a missing price currency must be rejected")
	}
	if _, err := client.Payments().Create(context.Background(), CreatePaymentParams{PriceAmount: "1", PriceCurrency: "usd"}); err == nil {
		t.Fatal("a missing pay currency must be rejected")
	}
	if _, err := client.Payments().Get(context.Background(), ""); err == nil {
		t.Fatal("an empty id must be rejected")
	}
	if _, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount: "1", PriceCurrency: "usd", PayCurrency: "all", IdempotencyKey: strings.Repeat("x", 300),
	}); err == nil {
		t.Fatal("an over-long idempotency key must be rejected")
	}
}

func TestCallbackURLsMustBeAbsoluteHTTPS(t *testing.T) {
	client := testClient(t, &fakeTransport{})
	for _, bad := range []string{"http://shop.example/hook", "https:opaque", "https://", "/relative"} {
		_, err := client.Payments().Create(context.Background(), CreatePaymentParams{
			PriceAmount: "1", PriceCurrency: "usd", PayCurrency: "all", IPNCallbackURL: bad,
		})
		if _, ok := IsValidationError(err); !ok {
			t.Errorf("%q must be rejected locally, got %v", bad, err)
		}
	}
}
