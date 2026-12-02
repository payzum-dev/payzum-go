package payzum

import (
	"bytes"
	"context"
	"io"
	"net/http"
)

// maxBodyBytes caps a response. No documented response is anywhere near this,
// so hitting it means a proxy or a hostile endpoint is streaming an error page
// at a merchant's server.
const maxBodyBytes = 8 << 20

// Transport is the seam between the SDK and the network.
//
// Exists so callers can supply their own HTTP stack (a client with a custom
// dialer, a proxy, an instrumented round tripper) and so tests can run without
// sockets. A payment SDK with zero runtime dependencies is a smaller
// supply-chain surface, which matters more here than the convenience of a
// fluent HTTP library.
type Transport interface {
	Do(req *http.Request) (*Response, error)
}

// Response is a raw HTTP response. The body stays bytes so signatures and
// decimal amounts are never re-encoded on the way in.
type Response struct {
	StatusCode int
	Body       []byte
	Header     http.Header
}

// RetryAfter returns the seconds the server asked us to wait, when it said so.
func (r *Response) RetryAfter() (int, bool) {
	if r == nil || r.Header == nil {
		return 0, false
	}

	value := r.Header.Get("Retry-After")
	if value == "" {
		return 0, false
	}

	return parseSeconds(value)
}

// IsIdempotentReplay reports whether the API replayed an earlier request.
func (r *Response) IsIdempotentReplay() bool {
	if r == nil || r.Header == nil {
		return false
	}
	return r.Header.Get("x-payzum-idempotent-replay") == "true"
}

// HTTPTransport is the default transport: net/http with a per-request timeout.
//
// The zero value is safe and keeps the security properties: redirects are never
// followed, so the API key is never replayed at another host.
type HTTPTransport struct {
	Client *http.Client
}

// NewHTTPTransport returns a transport with no client-level timeout; the
// per-request context carries the deadline instead, so one slow call cannot
// poison a shared client for everything else.
func NewHTTPTransport() *HTTPTransport {
	return &HTTPTransport{Client: defaultHTTPClient()}
}

func defaultHTTPClient() *http.Client {
	return &http.Client{
		// Never follow redirects: a redirect on an authenticated API call
		// would replay the API key at whatever host the redirect names.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Do performs the request and returns the raw response.
func (t *HTTPTransport) Do(req *http.Request) (*Response, error) {
	client := t.Client
	if client == nil {
		// The zero value must not fall back to http.DefaultClient, which
		// follows redirects and has no timeout.
		client = defaultHTTPClient()
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// The request context covers this read: the caller only cancels after Do
	// returns, so a slow body cannot outlive the configured timeout.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}

	if len(body) > maxBodyBytes {
		return nil, errBodyTooLarge
	}

	return &Response{StatusCode: resp.StatusCode, Body: body, Header: resp.Header}, nil
}

type bodyTooLargeError struct{}

func (bodyTooLargeError) Error() string { return "payzum: response body exceeds 8 MiB" }

var errBodyTooLarge = bodyTooLargeError{}

// newRequest builds a request bound to ctx and carrying the headers.
func newRequest(ctx context.Context, method, url string, body []byte, headers map[string]string) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}

	for key, value := range headers {
		req.Header.Set(key, value)
	}

	return req, nil
}
