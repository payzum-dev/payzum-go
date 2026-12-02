// Package payzum is the official Go SDK for the Payzum crypto payment API.
//
//	client, err := payzum.New(os.Getenv("PAYZUM_API_KEY"))
//	if err != nil { return err }
//
//	invoice, err := client.Payments().Create(ctx, payzum.CreatePaymentParams{
//		PriceAmount:   "49.99",
//		PriceCurrency: "usd",
//		PayCurrency:   "all", // let the buyer choose
//		OrderID:       "ORDER-12345",
//	})
//
// The dangerous parts — signature verification, exact decimals, the retry
// policy — are owned here so integrators do not re-implement them differently.
package payzum

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/url"
	"strings"
	"time"

	"github.com/payzum-dev/payzum-go/internal/jsonx"
	"github.com/payzum-dev/payzum-go/webhooks"
)

// Version of the SDK, mirrored in the User-Agent.
const Version = "0.1.0"

// Base URL of the production API. Note that api.payzum.com does NOT serve the
// API; this host does.
const (
	ProductionURL = "https://merchant.payzum.com"
	SandboxURL    = "https://staging.payzum.com"
)

// consistencyWindowSeconds is how long the API's best-effort idempotency dedup
// may take to converge. A create is never retried sooner than this.
const consistencyWindowSeconds = 60

// maxBackoff caps a single wait, including a hostile or broken Retry-After.
// Without it a server can park a merchant's goroutine for months, or overflow
// the duration and turn the backoff into a tight retry loop.
const maxBackoff = 60 * time.Second

// Config is validated once, at construction. Its zero value is usable: missing
// fields are filled from the production defaults.
type Config struct {
	APIKey     string
	BaseURL    string
	Timeout    time.Duration
	MaxRetries int
	UserAgent  string
}

// DefaultConfig returns a production configuration.
func DefaultConfig(apiKey string) Config {
	return Config{
		APIKey:     apiKey,
		BaseURL:    ProductionURL,
		Timeout:    30 * time.Second,
		MaxRetries: 3,
		UserAgent:  "payzum-go/" + Version,
	}
}

// withDefaults fills zero-valued fields so Config{APIKey: k} is usable.
func (c Config) withDefaults() Config {
	defaults := DefaultConfig(c.APIKey)
	if c.BaseURL == "" {
		c.BaseURL = defaults.BaseURL
	}
	if c.Timeout == 0 {
		c.Timeout = defaults.Timeout
	}
	if c.MaxRetries == 0 {
		c.MaxRetries = defaults.MaxRetries
	}
	if c.UserAgent == "" {
		c.UserAgent = defaults.UserAgent
	}
	return c
}

func (c Config) validate() error {
	// The server checks length >= 32 and nothing else — no hex, no fixed 64.
	// Being stricter here would reject keys the API accepts.
	if len(c.APIKey) < 32 {
		return &ValidationError{
			Field:   "apiKey",
			Message: "must be at least 32 characters; keys come from Dashboard → Settings → API Keys",
		}
	}

	if !strings.HasPrefix(c.BaseURL, "https://") {
		return &ValidationError{Field: "baseURL", Message: "must be https — the API key travels in a header"}
	}

	if c.Timeout < time.Second {
		return &ValidationError{Field: "timeout", Message: "must be at least 1s"}
	}

	if c.MaxRetries < 0 {
		return &ValidationError{Field: "maxRetries", Message: "cannot be negative"}
	}

	return nil
}

// Option configures a client.
//
// The interface is sealed on purpose: options are a closed set owned by the SDK,
// so a new one is additive rather than a promise about a shape third parties
// were allowed to depend on.
type Option interface {
	apply(*clientOptions)
}

type clientOptions struct {
	transport  Transport
	sleeper    func(context.Context, time.Duration) error
	baseURL    string
	timeout    time.Duration
	maxRetries *int
}

type optionFunc func(*clientOptions)

func (f optionFunc) apply(options *clientOptions) { f(options) }

// WithBaseURL points the client at another host, typically SandboxURL.
func WithBaseURL(baseURL string) Option {
	return optionFunc(func(options *clientOptions) { options.baseURL = baseURL })
}

// WithTimeout sets the per-request timeout.
func WithTimeout(timeout time.Duration) Option {
	return optionFunc(func(options *clientOptions) { options.timeout = timeout })
}

// WithMaxRetries sets the attempts after the first, for retryable failures only.
// Zero disables retries.
func WithMaxRetries(retries int) Option {
	return optionFunc(func(options *clientOptions) { options.maxRetries = &retries })
}

// WithTransport replaces the HTTP stack.
func WithTransport(transport Transport) Option {
	return optionFunc(func(options *clientOptions) { options.transport = transport })
}

// WithSleeper replaces the wait between retries. The function receives the
// context so it can be interrupted; returning an error aborts the retry.
func WithSleeper(sleeper func(context.Context, time.Duration) error) Option {
	return optionFunc(func(options *clientOptions) { options.sleeper = sleeper })
}

// Client is the entry point.
//
// The resources are reached through methods, not fields, so the struct stays
// immutable from the outside and a method can be added later without a breaking
// change.
type Client struct {
	config    Config
	transport Transport
	sleeper   func(context.Context, time.Duration) error

	payments   *Payments
	invoices   *Invoices
	currencies *Currencies
	rates      *Rates
}

// New builds a client for the production API.
func New(apiKey string, options ...Option) (*Client, error) {
	return NewWithConfig(DefaultConfig(apiKey), options...)
}

// NewSandbox builds a client for staging, which has isolated data and separate
// API keys from production.
func NewSandbox(apiKey string, options ...Option) (*Client, error) {
	config := DefaultConfig(apiKey)
	config.BaseURL = SandboxURL
	return NewWithConfig(config, options...)
}

// NewWithConfig builds a client from an explicit configuration.
//
// A zero Config.MaxRetries means "the default", so the zero value stays usable;
// to disable retries pass WithMaxRetries(0), which is applied after defaults.
func NewWithConfig(config Config, options ...Option) (*Client, error) {
	overrides := clientOptions{}
	for _, option := range options {
		option.apply(&overrides)
	}

	if overrides.baseURL != "" {
		config.BaseURL = overrides.baseURL
	}
	if overrides.timeout != 0 {
		config.Timeout = overrides.timeout
	}

	config = config.withDefaults()

	// Applied after the defaults: otherwise an explicit 0 would be read as
	// "unset" and silently become 3.
	if overrides.maxRetries != nil {
		config.MaxRetries = *overrides.maxRetries
	}

	if err := config.validate(); err != nil {
		return nil, err
	}

	transport := overrides.transport
	if transport == nil {
		transport = NewHTTPTransport()
	}

	sleeper := overrides.sleeper
	if sleeper == nil {
		sleeper = sleepContext
	}

	client := &Client{config: config, transport: transport, sleeper: sleeper}
	client.payments = &Payments{client: client}
	client.invoices = &Invoices{client: client}
	client.currencies = &Currencies{client: client}
	client.rates = &Rates{client: client}

	return client, nil
}

// Payments is the invoices resource on the merchant surface.
func (c *Client) Payments() *Payments { return c.payments }

// Invoices is the buyer surface, whose amounts are decimal-exact end to end.
func (c *Client) Invoices() *Invoices { return c.invoices }

// Currencies is the platform-wide catalogue.
func (c *Client) Currencies() *Currencies { return c.currencies }

// Rates exposes the public estimate and minimum-amount endpoints.
func (c *Client) Rates() *Rates { return c.rates }

// Webhooks returns a verifier for the given signing secret. Header names and
// algorithms are fixed internally; they are not configuration.
func (c *Client) Webhooks(secret string) (*webhooks.Verifier, error) {
	return webhooks.New(secret)
}

// WebhooksWithWindow returns a verifier with a custom replay window.
func (c *Client) WebhooksWithWindow(secret string, replayWindow time.Duration) (*webhooks.Verifier, error) {
	return webhooks.NewWithWindow(secret, replayWindow)
}

// Health queries GET /v1/status, unauthenticated. Useful as a connectivity
// probe before blaming your own network. (/health exists separately for the
// platform's own probes and is deliberately not exposed here.)
func (c *Client) Health(ctx context.Context) (map[string]any, error) {
	return c.request(ctx, requestOptions{
		method:        "GET",
		path:          "/v1/status",
		authenticated: false,
		retryable:     true,
	})
}

// ConsistencyWindow returns how long a create retry waits for the API's
// idempotency dedup to converge.
func (c *Client) ConsistencyWindow() time.Duration {
	return consistencyWindowSeconds * time.Second
}

// BaseURL is the host this client talks to.
func (c *Client) BaseURL() string { return c.config.BaseURL }

type requestOptions struct {
	method        string
	path          string
	query         map[string]string
	json          map[string]any
	extraHeaders  map[string]string
	authenticated bool
	retryable     bool
	exactFields   []string
	minRetryDelay time.Duration
}

func (c *Client) request(ctx context.Context, options requestOptions) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	endpoint, headers, body, err := c.prepare(options)
	if err != nil {
		return nil, err
	}

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, &TransportError{Op: "request cancelled", Err: err}
		}

		response, transportErr, err := c.attempt(ctx, options.method, endpoint, body, headers)
		if err != nil {
			return nil, err
		}

		if transportErr != nil {
			// No response came back, so the server's state is unknown.
			if !options.retryable || attempt >= c.config.MaxRetries {
				return nil, &TransportError{Op: options.method + " " + options.path, Err: transportErr}
			}
			if err := c.backoff(ctx, attempt+1, 0, false, options.minRetryDelay); err != nil {
				return nil, err
			}
			continue
		}

		if response.StatusCode >= 200 && response.StatusCode < 300 {
			return decodeSuccess(response)
		}

		apiErr := toAPIError(response)
		if !options.retryable || !apiErr.IsRetryable() || attempt >= c.config.MaxRetries {
			return nil, apiErr
		}

		if err := c.backoff(ctx, attempt+1, apiErr.RetryAfterSeconds, apiErr.HasRetryAfter, options.minRetryDelay); err != nil {
			return nil, err
		}
	}
}

// prepare builds everything that stays the same across retries, so a retried
// request is byte-for-byte the one that was first sent.
func (c *Client) prepare(options requestOptions) (string, map[string]string, []byte, error) {
	headers := map[string]string{
		"Accept":     "application/json",
		"User-Agent": c.config.UserAgent,
	}
	for key, value := range options.extraHeaders {
		headers[key] = value
	}

	if options.authenticated {
		headers["x-api-key"] = c.config.APIKey
	}

	var body []byte
	if options.json != nil {
		headers["Content-Type"] = "application/json"
		encoded, err := jsonx.EncodeWithExactNumbers(options.json, options.exactFields)
		if err != nil {
			return "", nil, nil, &ValidationError{Field: "body", Message: err.Error()}
		}
		body = encoded
	}

	endpoint := strings.TrimRight(c.config.BaseURL, "/") + options.path
	if len(options.query) > 0 {
		values := url.Values{}
		for key, value := range options.query {
			values.Set(key, value)
		}
		endpoint += "?" + values.Encode()
	}

	return endpoint, headers, body, nil
}

// attempt performs one HTTP exchange under the per-request timeout. It returns
// the transport failure separately from a local error: only the former is
// retryable.
func (c *Client) attempt(ctx context.Context, method, endpoint string, body []byte, headers map[string]string) (*Response, error, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, c.config.Timeout)
	defer cancel()

	req, err := newRequest(attemptCtx, method, endpoint, body, headers)
	if err != nil {
		return nil, nil, err
	}

	response, transportErr := c.transport.Do(req)
	if transportErr != nil {
		return nil, transportErr, nil
	}

	if response == nil {
		return nil, nil, &TransportError{Op: method + " " + endpoint, Err: errors.New("transport returned no response")}
	}

	return response, nil, nil
}

func decodeSuccess(response *Response) (map[string]any, error) {
	if len(response.Body) == 0 {
		return map[string]any{}, nil
	}
	return jsonx.DecodeLossless(response.Body)
}

// backoff honours Retry-After when present; otherwise exponential backoff with
// jitter, so a fleet of workers does not resynchronise into a thundering herd
// after a shared outage. Either way the delay never dips below the per-request
// floor (the consistency window, for creates) and never exceeds maxBackoff.
//
// The wait is interruptible: a cancelled caller stops waiting immediately
// instead of parking a goroutine for the full delay.
func (c *Client) backoff(ctx context.Context, attempt, retryAfter int, hasRetryAfter bool, floor time.Duration) error {
	base := time.Duration(0)
	if hasRetryAfter {
		// Clamp before multiplying: a huge Retry-After used to overflow into a
		// negative duration and turn the backoff into a tight retry loop.
		if retryAfter > int(maxBackoff/time.Second) {
			retryAfter = int(maxBackoff / time.Second)
		}
		base = time.Duration(retryAfter) * time.Second
	} else {
		base = exponentialDelay(attempt)
	}

	if base < floor {
		base = floor
	}
	if base > maxBackoff {
		base = maxBackoff
	}

	// Jitter only de-synchronises a fleet; it is not a secret, so a
	// non-cryptographic source is the right tool.
	jitter := time.Duration(rand.IntN(1000)) * time.Millisecond //nolint:gosec // G404: jitter, not a secret

	return c.sleeper(ctx, base+jitter)
}

// exponentialDelay is 2^attempt seconds, capped at maxBackoff before it is
// computed. A large MaxRetries would otherwise overflow time.Duration into a
// negative value and turn the backoff into a tight retry loop.
func exponentialDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if float64(attempt) >= math.Log2(maxBackoff.Seconds()) {
		return maxBackoff
	}
	return time.Duration(1<<uint(attempt)) * time.Second
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return &TransportError{Op: "backoff cancelled", Err: ctx.Err()}
	case <-timer.C:
		return nil
	}
}

func toAPIError(response *Response) *APIError {
	decoded, err := jsonx.DecodeLossless(response.Body)
	if err != nil {
		message := strings.TrimSpace(string(response.Body))
		if message == "" {
			message = "non-JSON error response"
		}
		// A proxy error page is not an API error, but it still has to surface as
		// something typed rather than crash the caller.
		return &APIError{StatusCode: response.StatusCode, Code: "UNKNOWN", Message: message}
	}

	raw, _ := decoded["code"].(string)
	if raw == "" {
		raw = "UNKNOWN"
	}

	message, _ := decoded["message"].(string)
	slug, _ := decoded["error"].(string)

	retryAfter, hasRetryAfter := response.RetryAfter()

	return &APIError{
		StatusCode:        response.StatusCode,
		Code:              raw,
		Known:             knownCode(raw),
		Message:           message,
		LegacySlug:        slug,
		RetryAfterSeconds: retryAfter,
		HasRetryAfter:     hasRetryAfter,
	}
}

// createPayment posts an invoice. Retries are enabled only when the caller
// supplied an Idempotency-Key, and even then the first backoff clears the
// consistency window rather than firing immediately: the API's dedup is
// best-effort and it does not enforce order_id uniqueness, so a blind retry can
// mint a second real invoice.
func (c *Client) createPayment(ctx context.Context, payload map[string]any, idempotencyKey string) (map[string]any, error) {
	headers := map[string]string{}

	if idempotencyKey != "" {
		if len(idempotencyKey) > 255 {
			return nil, &ValidationError{Field: "idempotencyKey", Message: "must be 1-255 characters"}
		}
		headers["Idempotency-Key"] = idempotencyKey
	}

	created, err := c.request(ctx, requestOptions{
		method:        "POST",
		path:          "/v1/payment",
		json:          payload,
		extraHeaders:  headers,
		authenticated: true,
		retryable:     idempotencyKey != "",
		exactFields:   []string{"price_amount"},
		minRetryDelay: consistencyWindowSeconds * time.Second,
	})
	if err != nil {
		return nil, err
	}

	// A 201 without a checkout URL is a real state, not a success: the gateway
	// has no checkout base configured, or the draft is still unresolved.
	if text, ok := created["invoice_url"].(string); !ok || text == "" {
		if paymentID, ok := created["payment_id"].(string); ok && paymentID != "" {
			return created, fmt.Errorf("%w (payment_id %s)", ErrNoInvoiceURL, paymentID)
		}
		return created, ErrNoInvoiceURL
	}

	return created, nil
}

// IsAPIError reports whether err came from the API, and returns it.
func IsAPIError(err error) (*APIError, bool) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr, true
	}
	return nil, false
}

// IsTransportError reports whether no HTTP response came back at all.
func IsTransportError(err error) (*TransportError, bool) {
	var transportErr *TransportError
	if errors.As(err, &transportErr) {
		return transportErr, true
	}
	return nil, false
}

// IsValidationError reports whether err was raised locally before any request.
func IsValidationError(err error) (*ValidationError, bool) {
	var validationErr *ValidationError
	if errors.As(err, &validationErr) {
		return validationErr, true
	}
	return nil, false
}

// requirePositiveAmount validates an amount with the same grammar the encoder
// emits. Using strconv.ParseFloat here would accept "NaN", "Inf", "0x1p-2" and
// "1_000", and would reject a valid amount with more than ~308 digits.
func requirePositiveAmount(field, amount string) error {
	if amount == "" {
		return &ValidationError{Field: field, Message: "is required"}
	}

	if !jsonx.PositiveDecimal(amount) {
		return &ValidationError{Field: field, Message: "must be a positive decimal string"}
	}

	return nil
}
