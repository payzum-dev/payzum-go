package payzum

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeTransport records requests and replays a scripted response queue, so the
// client can be tested without sockets.
type fakeTransport struct {
	responses []*Response
	errs      []error
	calls     []recorded
}

type recorded struct {
	method string
	url    string
	header http.Header
	body   string
}

func (f *fakeTransport) Do(req *http.Request) (*Response, error) {
	body := ""
	if req.Body != nil {
		raw, _ := io.ReadAll(req.Body)
		body = string(raw)
	}
	f.calls = append(f.calls, recorded{
		method: req.Method,
		url:    req.URL.String(),
		header: req.Header.Clone(),
		body:   body,
	})

	index := len(f.calls) - 1

	if index < len(f.errs) && f.errs[index] != nil {
		return nil, f.errs[index]
	}

	if index < len(f.responses) && f.responses[index] != nil {
		return f.responses[index], nil
	}

	return &Response{StatusCode: 200, Body: []byte("{}"), Header: http.Header{}}, nil
}

func jsonResponse(status int, body string) *Response {
	return &Response{StatusCode: status, Body: []byte(body), Header: http.Header{"Content-Type": {"application/json"}}}
}

func createdInvoice(id string) *Response {
	return jsonResponse(201, `{"payment_id":"`+id+`","payment_status":"waiting","invoice_url":"https://checkout.example/`+id+`","pay_currency":null}`)
}

func errorResponse(status int, code string, headers map[string]string) *Response {
	header := http.Header{"Content-Type": {"application/json"}}
	for key, value := range headers {
		header.Set(key, value)
	}

	return &Response{
		StatusCode: status,
		Body:       []byte(`{"statusCode":` + strconv.Itoa(status) + `,"code":"` + code + `","message":"x"}`),
		Header:     header,
	}
}

// sleeps records the backoff durations without waiting.
var sleeps []time.Duration

func testClient(t *testing.T, transport Transport, options ...Option) *Client {
	t.Helper()

	all := append([]Option{
		WithTransport(transport),
		WithSleeper(func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}),
	}, options...)

	client, err := New(strings.Repeat("k", 64), all...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return client
}

func TestConfigGuards(t *testing.T) {
	if _, err := New("too-short"); err == nil {
		t.Fatal("a short API key must be rejected")
	}

	if _, err := New(strings.Repeat("k", 32)); err != nil {
		t.Fatalf("a 32-character key is accepted by the server: %v", err)
	}

	_, err := NewWithConfig(Config{
		APIKey:  strings.Repeat("k", 64),
		BaseURL: "http://merchant.payzum.com",
	})
	if err == nil {
		t.Fatal("plain http must be rejected: the API key travels in a header")
	}

	_, err = NewWithConfig(Config{
		APIKey:  strings.Repeat("k", 64),
		Timeout: 500 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("a timeout below one second must be rejected")
	}

	_, err = New(strings.Repeat("k", 64), WithMaxRetries(-1))
	if err == nil {
		t.Fatal("a negative retry budget must be rejected")
	}
}

func TestConfigZeroValueIsUsable(t *testing.T) {
	// Only the key is set: the rest must come from the defaults.
	client, err := NewWithConfig(Config{APIKey: strings.Repeat("k", 64)}, WithTransport(&fakeTransport{}))
	if err != nil {
		t.Fatalf("a zero-valued Config must be usable: %v", err)
	}
	if client.BaseURL() != ProductionURL || client.ConsistencyWindow() != 60*time.Second {
		t.Fatalf("defaults not applied: %s %s", client.BaseURL(), client.ConsistencyWindow())
	}
}

func TestRetryPolicy(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		errorResponse(500, "INTERNAL_ERROR", nil),
		jsonResponse(200, `{"data":[],"limit":10,"page":0,"pagesCount":0,"total":0}`),
	}}
	client := testClient(t, transport)
	if _, err := client.Payments().List(context.Background(), DefaultListOptions()); err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(transport.calls) != 2 {
		t.Fatalf("INTERNAL_ERROR should be retried once, got %d calls", len(transport.calls))
	}

	// QUOTA_EXCEEDED is a 429 that must not be retried.
	transport = &fakeTransport{responses: []*Response{errorResponse(429, "QUOTA_EXCEEDED", nil)}}
	client = testClient(t, transport)
	_, err := client.Payments().List(context.Background(), DefaultListOptions())
	apiErr, ok := IsAPIError(err)
	if !ok || apiErr.IsRetryable() {
		t.Fatalf("QUOTA_EXCEEDED must not be retryable: %#v", err)
	}
	if len(transport.calls) != 1 {
		t.Fatalf("QUOTA_EXCEEDED must not be retried, got %d calls", len(transport.calls))
	}
}

func TestRateProviderDownIsRetried(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		errorResponse(503, "RATE_PROVIDER_DOWN", nil),
		jsonResponse(200, `{"estimated_amount":"1"}`),
	}}
	client := testClient(t, transport)

	if _, err := client.Rates().Estimate(context.Background(), "10.00", "usd", "usdcmatic"); err != nil {
		t.Fatalf("Estimate: %v", err)
	}
	if len(transport.calls) != 2 {
		t.Fatalf("RATE_PROVIDER_DOWN should be retried, got %d calls", len(transport.calls))
	}
}

func TestRetryAfterIsHonoured(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		errorResponse(429, "RATE_LIMIT_EXCEEDED", map[string]string{"retry-after": "60"}),
		jsonResponse(200, `{}`),
	}}

	sleeps = nil
	client := testClient(t, transport)

	if _, err := client.Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}

	if len(sleeps) == 0 || sleeps[0] < 60*time.Second {
		t.Fatalf("Retry-After must win over backoff, slept %v", sleeps)
	}
}

func TestRetryAfterIsClamped(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		errorResponse(429, "RATE_LIMIT_EXCEEDED", map[string]string{"retry-after": "9223372036854775807"}),
		jsonResponse(200, `{}`),
	}}

	sleeps = nil
	client := testClient(t, transport)

	if _, err := client.Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}

	if len(sleeps) == 0 || sleeps[0] < 0 || sleeps[0] > maxBackoff+time.Second {
		t.Fatalf("an absurd Retry-After must be clamped, slept %v", sleeps)
	}
}

func TestCreateIsNeverRetriedWithoutKey(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{errorResponse(500, "INTERNAL_ERROR", nil)}}
	client := testClient(t, transport)

	_, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount:   "1.00",
		PriceCurrency: "usd",
		PayCurrency:   "all",
	})
	if err == nil {
		t.Fatal("expected the 500 to surface")
	}
	if len(transport.calls) != 1 {
		t.Fatalf("create without a key must make exactly one call, got %d", len(transport.calls))
	}
}

func TestCreateWithKeyWaitsOutTheConsistencyWindow(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		errorResponse(500, "INTERNAL_ERROR", nil),
		createdInvoice("pzi_x"),
	}}

	sleeps = nil
	client := testClient(t, transport)

	invoice, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount:    "1.00",
		PriceCurrency:  "usd",
		PayCurrency:    "all",
		IdempotencyKey: "order-1",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if invoice.String("payment_id") != "pzi_x" {
		t.Fatalf("payment_id = %q", invoice.String("payment_id"))
	}

	if len(transport.calls) != 2 {
		t.Fatalf("create with a key should retry once, got %d calls", len(transport.calls))
	}

	if got := transport.calls[0].header.Get("Idempotency-Key"); got != "order-1" {
		t.Fatalf("Idempotency-Key header = %q", got)
	}

	if len(sleeps) == 0 || sleeps[0] < time.Duration(consistencyWindowSeconds)*time.Second {
		t.Fatalf("first retry must clear the consistency window, slept %v", sleeps)
	}

	// The retried request must carry the same body, not an empty one.
	if transport.calls[1].body != transport.calls[0].body {
		t.Fatalf("retried body differs: %q vs %q", transport.calls[1].body, transport.calls[0].body)
	}
}

func TestContextCancellationStopsRetries(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		errorResponse(500, "INTERNAL_ERROR", nil),
		errorResponse(500, "INTERNAL_ERROR", nil),
	}}

	sleeps = nil
	client := testClient(t, transport, WithSleeper(func(ctx context.Context, _ time.Duration) error {
		// The caller cancels while the client is waiting to retry.
		return ctx.Err()
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := client.Health(ctx)
	if err == nil {
		t.Fatal("a cancelled context must surface an error")
	}
	if _, ok := IsTransportError(err); !ok {
		t.Fatalf("a cancellation must be a transport error, got %#v", err)
	}
	if len(transport.calls) != 0 {
		t.Fatalf("no request should be sent with a dead context, got %d", len(transport.calls))
	}
}

func TestMoneyIsNeverAFloat(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(201, `{"payment_id":"pzi_x","invoice_url":"https://checkout.example/x","price_amount":0.123456789012345678,"actually_paid":12345678901234567890}`),
	}}
	client := testClient(t, transport)

	invoice, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount:   "0.123456789012345678",
		PriceCurrency: "usd",
		PayCurrency:   "usdcmatic",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if got := invoice.String("price_amount"); got != "0.123456789012345678" {
		t.Fatalf("inbound amount lost digits: %q", got)
	}

	if got := invoice.String("actually_paid"); got != "12345678901234567890" {
		t.Fatalf("inbound integer lost digits: %q", got)
	}

	sent := transport.calls[0].body
	if !strings.Contains(sent, `"price_amount":0.123456789012345678`) {
		t.Fatalf("outbound amount must be an exact JSON number, got %s", sent)
	}
	if strings.Contains(sent, `"price_amount":"`) {
		t.Fatalf("outbound amount must not be a string, got %s", sent)
	}
}

func TestOnlyTheNamedFieldIsUnquoted(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{createdInvoice("pzi_x")}}
	client := testClient(t, transport)

	_, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount:   "49.99",
		PriceCurrency: "usd",
		PayCurrency:   "usdcmatic",
		OrderID:       "ORDER-49.99",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if !strings.Contains(transport.calls[0].body, `"order_id":"ORDER-49.99"`) {
		t.Fatalf("a lookalike value must stay a string: %s", transport.calls[0].body)
	}
}

func TestCreateWithoutInvoiceURLIsReported(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(201, `{"payment_id":"pzi_x","payment_status":"waiting","invoice_url":null}`),
	}}
	client := testClient(t, transport)

	invoice, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount:   "1.00",
		PriceCurrency: "usd",
		PayCurrency:   "all",
	})
	if !errors.Is(err, ErrNoInvoiceURL) {
		t.Fatalf("a 201 without invoice_url must be reported, got %v", err)
	}
	if invoice.String("payment_id") != "pzi_x" {
		t.Fatal("the draft must still be returned so the caller can read it by id")
	}
}

func TestErrorsMapToCodes(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{errorResponse(404, "PAYMENT_NOT_FOUND", nil)}}
	client := testClient(t, transport)

	_, err := client.Payments().Get(context.Background(), "conf-notfound")
	if !errors.Is(err, CodePaymentNotFound) {
		t.Fatalf("errors.Is(CodePaymentNotFound) should match, got %v", err)
	}

	transport = &fakeTransport{responses: []*Response{errorResponse(400, "SOMETHING_NEW", nil)}}
	client = testClient(t, transport)
	_, err = client.Payments().Get(context.Background(), "x")
	apiErr, ok := IsAPIError(err)
	if !ok || apiErr.Code != "SOMETHING_NEW" || apiErr.Known != "" {
		t.Fatalf("unknown codes must be surfaced, got %#v", err)
	}
}

func TestLegacySlugFromTheWire(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(404, `{"statusCode":404,"code":"PAYMENT_NOT_FOUND","error":"invalid_invoice_id","message":"nope"}`),
	}}
	client := testClient(t, transport)

	_, err := client.Payments().Get(context.Background(), "x")
	apiErr, ok := IsAPIError(err)
	if !ok || apiErr.LegacySlug != "invalid_invoice_id" {
		t.Fatalf("the buyer slug must be read from the wire, got %#v", err)
	}
}

func TestNonJSONErrorSurfaces(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{{
		StatusCode: 502,
		Body:       []byte("<html>502 Bad Gateway</html>"),
		Header:     http.Header{"Content-Type": {"text/html"}},
	}}}
	client := testClient(t, transport)

	_, err := client.Payments().Get(context.Background(), "x")
	apiErr, ok := IsAPIError(err)
	if !ok || apiErr.StatusCode != 502 || apiErr.Code != "UNKNOWN" {
		t.Fatalf("a proxy error page must surface as an API error, got %#v", err)
	}
}

func TestTransportFailureIsTyped(t *testing.T) {
	networkErr := errors.New("dial tcp: connection refused")
	transport := &fakeTransport{errs: []error{networkErr, networkErr, networkErr, networkErr}}
	client := testClient(t, transport)

	_, err := client.Health(context.Background())
	transportErr, ok := IsTransportError(err)
	if !ok || transportErr.Err == nil {
		t.Fatalf("a transport failure must be typed and unwrappable, got %#v", err)
	}
	if !errors.Is(err, networkErr) {
		t.Fatal("errors.Is must reach the underlying network error")
	}
}

func TestClientPreservesDecimalsOnGet(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(200, `{"pay_amount":0.123456789012345678,"order_id":"conf-1"}`),
	}}
	client := testClient(t, transport)

	invoice, err := client.Payments().Get(context.Background(), "pzi_x")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := invoice.String("pay_amount"); got != "0.123456789012345678" {
		t.Fatalf("pay_amount = %q", got)
	}
	if got, ok := invoice.Number("pay_amount"); !ok || got != "0.123456789012345678" {
		t.Fatalf("Number = %q, %v", got, ok)
	}
}

func TestListGuards(t *testing.T) {
	client := testClient(t, &fakeTransport{})

	cases := []ListOptions{
		{Limit: 0, Page: 0, SortBy: "created_at", OrderBy: "desc"},
		{Limit: 10, Page: 0, SortBy: "", OrderBy: "desc"},
		{Limit: 0, Page: 0, SortBy: "nonsense", OrderBy: "desc"},
		{Limit: 101, Page: 0, SortBy: "created_at", OrderBy: "desc"},
		{Limit: 10, Page: -1, SortBy: "created_at", OrderBy: "desc"},
		{Limit: 10, Page: 0, SortBy: "created_at", OrderBy: "sideways"},
	}

	for _, options := range cases {
		if _, err := client.Payments().List(context.Background(), options); err == nil {
			t.Fatalf("expected %#v to be rejected locally", options)
		}
	}
}

func TestListParsesThePage(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(200, `{"data":[{"payment_id":"pzi_a"}],"limit":10,"page":0,"pagesCount":2,"total":2}`),
	}}
	client := testClient(t, transport)

	page, err := client.Payments().List(context.Background(), DefaultListOptions())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(page.Items) != 1 || page.Total != 2 || page.PagesCount != 2 || page.Limit != 10 {
		t.Fatalf("page = %#v", page)
	}
}

func TestPublicEndpointsSendNoAPIKey(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		jsonResponse(200, `{"status":"ok"}`),
		jsonResponse(200, `{"currencies":[],"currencies_detailed":[{"code":"usdcmatic","symbol":"usdc","chain":"matic","min_amount_usd":"2"}]}`),
	}}
	client := testClient(t, transport)

	if _, err := client.Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}

	if transport.calls[0].header.Get("x-api-key") != "" {
		t.Fatal("the health probe must not send the API key")
	}
	if transport.calls[0].header.Get("Content-Type") != "" {
		t.Fatal("a GET must not send a Content-Type")
	}

	if !strings.HasSuffix(transport.calls[0].url, "/v1/status") {
		t.Fatalf("health must hit /v1/status, got %s", transport.calls[0].url)
	}

	currencies, err := client.Currencies().List(context.Background())
	if err != nil {
		t.Fatalf("Currencies.List: %v", err)
	}
	if len(currencies) != 1 || currencies[0].Network != "matic" || currencies[0].Code != "usdcmatic" {
		t.Fatalf("currencies_detailed must be read and mapped, got %#v", currencies)
	}
	if transport.calls[1].header.Get("x-api-key") != "" {
		t.Fatal("the currencies catalogue must not send the API key")
	}

	// Cached: a second call must not hit the network.
	if _, err := client.Currencies().List(context.Background()); err != nil {
		t.Fatalf("Currencies.List: %v", err)
	}
	if len(transport.calls) != 2 {
		t.Fatalf("the catalogue must be cached, got %d calls", len(transport.calls))
	}
}

func TestUserAgent(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{jsonResponse(200, `{}`)}}
	client := testClient(t, transport)

	if _, err := client.Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}

	if got := transport.calls[0].header.Get("User-Agent"); got != "payzum-go/"+Version {
		t.Fatalf("User-Agent = %q", got)
	}
}

func TestStatusMapping(t *testing.T) {
	finished, err := FromMerchant("finished")
	if err != nil || !finished.IsPaid() || !finished.IsTerminal() {
		t.Fatalf("finished = %v, %v", finished, err)
	}

	if _, err := FromMerchant("unconfirmed"); err == nil {
		t.Fatal("unconfirmed does not exist and must be rejected")
	}

	overpaid, err := FromBuyer("overpaid")
	if err != nil || overpaid != StatusFinished {
		t.Fatalf("overpaid = %v, %v", overpaid, err)
	}

	cancelled, err := FromBuyer("cancelled")
	if err != nil || cancelled != StatusFailed {
		t.Fatalf("cancelled = %v, %v", cancelled, err)
	}

	if StatusPartiallyPaid.IsPaid() || StatusWaiting.IsTerminal() {
		t.Fatal("only finished is paid, and waiting is not terminal")
	}
}

func TestErrorCodeSet(t *testing.T) {
	codes := ErrorCodes()
	if len(codes) != 16 {
		t.Fatalf("expected 16 documented codes, got %d", len(codes))
	}

	retryable := 0
	for _, code := range codes {
		if code.IsRetryable() {
			retryable++
		}
	}
	if retryable != 3 {
		t.Fatalf("expected exactly three retryable codes, got %d", retryable)
	}

	if CodeQuotaExceeded.IsRetryable() {
		t.Fatal("QUOTA_EXCEEDED arrives as a 429 but must not be retried")
	}
}

func TestResourceGuards(t *testing.T) {
	client := testClient(t, &fakeTransport{})

	if _, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount:   "1",
		PriceCurrency: "usd",
		PayCurrency:   "all",
		PricingMode:   "direct",
	}); err == nil {
		t.Fatal(`pricing_mode "direct" with pay_currency "all" must be rejected locally`)
	}

	if _, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount: "1", PriceCurrency: "usd", PayCurrency: "all", PricingMode: "drect",
	}); err == nil {
		t.Fatal("an unknown pricing mode must be rejected locally")
	}

	for _, amount := range []string{"0", "0.00", "NaN", "Inf", "+1", "1_000", "0x1p-2", "-1"} {
		if _, err := client.Payments().Create(context.Background(), CreatePaymentParams{
			PriceAmount: amount, PriceCurrency: "usd", PayCurrency: "all",
		}); err == nil {
			t.Fatalf("%q must be rejected as an amount", amount)
		}
	}

	if _, err := client.Invoices().Status(context.Background(), "not-an-id"); err == nil {
		t.Fatal("a malformed invoice id must be rejected locally")
	}

	if _, err := client.Payments().Create(context.Background(), CreatePaymentParams{
		PriceAmount: "1", PriceCurrency: "usd", PayCurrency: "all",
		IPNCallbackURL: "http://insecure.example/webhook",
	}); err == nil {
		t.Fatal("a plaintext callback URL must be rejected")
	}
}

func TestWithMaxRetriesZeroDisablesRetries(t *testing.T) {
	transport := &fakeTransport{responses: []*Response{
		errorResponse(500, "INTERNAL_ERROR", nil),
		errorResponse(500, "INTERNAL_ERROR", nil),
	}}
	client := testClient(t, transport, WithMaxRetries(0))

	if _, err := client.Health(context.Background()); err == nil {
		t.Fatal("a 500 with retries disabled must surface")
	}
	if len(transport.calls) != 1 {
		t.Fatalf("WithMaxRetries(0) must make exactly one call, made %d", len(transport.calls))
	}
}

func TestExponentialBackoffNeverOverflows(t *testing.T) {
	for _, attempt := range []int{-1, 0, 1, 5, 6, 62, 63, 64, 1000} {
		delay := exponentialDelay(attempt)
		if delay <= 0 || delay > maxBackoff {
			t.Fatalf("attempt %d: delay %v must be in (0, %v]", attempt, delay, maxBackoff)
		}
	}
	if exponentialDelay(1) != 2*time.Second {
		t.Fatalf("attempt 1 = %v, want 2s", exponentialDelay(1))
	}
	if exponentialDelay(70) != maxBackoff {
		t.Fatalf("a huge attempt must clamp to maxBackoff, got %v", exponentialDelay(70))
	}
}
