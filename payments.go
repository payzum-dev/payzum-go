package payzum

import (
	"context"
	"errors"
	"net/url"
	"strconv"
)

// Payment is the loose shape of an invoice. The API returns more fields than
// this; the SDK leaves them in map form so a new field never breaks a caller.
// Money is always a decimal string.
type Payment map[string]any

// String reads a string field. Numbers decoded by this SDK are strings too, so
// amounts work; use Number for an explicit amount read.
func (p Payment) String(key string) string {
	value, _ := p[key].(string)
	return value
}

// Number reads a monetary/numeric field, returning its exact decimal text.
func (p Payment) Number(key string) (string, bool) {
	value, ok := p[key].(string)
	return value, ok
}

// IsNull reports a field that is present and null, which the API documents for
// pay_address, pay_amount and pay_currency on a draft.
func (p Payment) IsNull(key string) bool {
	value, present := p[key]
	return present && value == nil
}

// Has reports whether a field is present at all.
func (p Payment) Has(key string) bool {
	_, present := p[key]
	return present
}

// CreatePaymentParams is the input to Payments.Create.
//
// Amounts are strings so nothing is rounded on the way in. PayCurrency accepts
// an NP code (usdttrc20), a bare symbol combined with Network, or "all" to let
// the buyer pick.
type CreatePaymentParams struct {
	PriceAmount      string
	PriceCurrency    string
	PayCurrency      string
	PricingMode      string
	OrderID          string
	OrderDescription string
	Network          string
	IPNCallbackURL   string
	SuccessURL       string
	CancelURL        string
	// IdempotencyKey makes a retry safe. Without one, a create is never
	// retried automatically — see the package documentation.
	IdempotencyKey string
}

// Payments is the invoices resource on the merchant surface.
type Payments struct {
	client *Client
}

// ErrNoInvoiceURL means a create succeeded but carries no checkout URL, which
// happens when the gateway has no checkout base configured. The draft still
// exists; read it by payment_id.
var ErrNoInvoiceURL = errors.New("payzum: invoice has no invoice_url")

// Create posts a new invoice.
func (p *Payments) Create(ctx context.Context, params CreatePaymentParams) (Payment, error) {
	pricingMode, err := validateCreate(params)
	if err != nil {
		return nil, err
	}

	payload := map[string]any{
		"price_amount":   params.PriceAmount,
		"price_currency": params.PriceCurrency,
		"pay_currency":   params.PayCurrency,
		"pricing_mode":   pricingMode,
	}

	optional := map[string]string{
		"order_id":          params.OrderID,
		"order_description": params.OrderDescription,
		"network":           params.Network,
		"ipn_callback_url":  params.IPNCallbackURL,
		"success_url":       params.SuccessURL,
		"cancel_url":        params.CancelURL,
	}
	for key, value := range optional {
		if value != "" {
			payload[key] = value
		}
	}

	created, err := p.client.createPayment(ctx, payload, params.IdempotencyKey)
	if errors.Is(err, ErrNoInvoiceURL) {
		// The draft exists; hand it back with the error so it can be read by id.
		return Payment(created), err
	}
	if err != nil {
		return nil, err
	}

	return Payment(created), nil
}

// validateCreate checks everything the API would reject, locally, and returns
// the effective pricing mode.
func validateCreate(params CreatePaymentParams) (string, error) {
	pricingMode := params.PricingMode
	if pricingMode == "" {
		pricingMode = "fiat"
	}

	if pricingMode != "fiat" && pricingMode != "direct" {
		return "", &ValidationError{Field: "pricingMode", Message: `must be "fiat" or "direct"`}
	}

	// The API rejects this combination with INVALID_REQUEST; catching it here
	// saves a round trip and names the problem plainly.
	if pricingMode == "direct" && params.PayCurrency == "all" {
		return "", &ValidationError{
			Field:   "payCurrency",
			Message: `pricing_mode "direct" cannot be combined with pay_currency "all"`,
		}
	}

	if err := requirePositiveAmount("priceAmount", params.PriceAmount); err != nil {
		return "", err
	}

	if params.PriceCurrency == "" {
		return "", &ValidationError{Field: "priceCurrency", Message: "is required"}
	}

	if params.PayCurrency == "" {
		return "", &ValidationError{Field: "payCurrency", Message: "is required"}
	}

	// A slice, not a map: with several bad URLs the same one is reported every
	// time.
	for _, candidate := range []struct{ field, value string }{
		{"ipnCallbackURL", params.IPNCallbackURL},
		{"successURL", params.SuccessURL},
		{"cancelURL", params.CancelURL},
	} {
		if err := requireHTTPS(candidate.field, candidate.value); err != nil {
			return "", err
		}
	}

	return pricingMode, nil
}

// Get reads one invoice by Payzum payment_id or by your own order_id, so there
// is no need to keep a mapping table on your side.
func (p *Payments) Get(ctx context.Context, idOrOrderID string) (Payment, error) {
	if idOrOrderID == "" {
		return nil, &ValidationError{Field: "idOrOrderID", Message: "is required"}
	}

	read, err := p.client.request(ctx, requestOptions{
		method:        "GET",
		path:          "/v1/payment/" + url.PathEscape(idOrOrderID),
		authenticated: true,
		retryable:     true,
	})
	if err != nil {
		return nil, err
	}

	return Payment(read), nil
}

// ListOptions configures List.
type ListOptions struct {
	Limit   int
	Page    int
	SortBy  string
	OrderBy string
}

// DefaultListOptions are the API defaults.
func DefaultListOptions() ListOptions {
	return ListOptions{Limit: 10, Page: 0, SortBy: "created_at", OrderBy: "desc"}
}

// PaymentPage is the typed pagination envelope.
type PaymentPage struct {
	Items      []Payment
	Limit      int
	Page       int
	PagesCount int
	Total      int
}

// List returns invoices, newest first by default.
//
// Pagination is page (zero-based) plus limit — not an offset. Drafts created
// with pay_currency="all" that the buyer never resolved are not listed; fetch
// those by id.
//
// An empty ListOptions means the defaults; anything else is validated strictly,
// because the server silently falls back to created_at for an unrecognised
// sortBy, which turns a typo into quietly wrong ordering.
func (p *Payments) List(ctx context.Context, options ListOptions) (PaymentPage, error) {
	if options == (ListOptions{}) {
		options = DefaultListOptions()
	}

	if options.Limit < 1 || options.Limit > 100 {
		return PaymentPage{}, &ValidationError{Field: "limit", Message: "must be between 1 and 100"}
	}

	if options.Page < 0 {
		return PaymentPage{}, &ValidationError{Field: "page", Message: "is zero-based and cannot be negative"}
	}

	if options.SortBy != "created_at" && options.SortBy != "updated_at" {
		return PaymentPage{}, &ValidationError{Field: "sortBy", Message: `must be "created_at" or "updated_at"`}
	}

	if options.OrderBy != "asc" && options.OrderBy != "desc" {
		return PaymentPage{}, &ValidationError{Field: "orderBy", Message: `must be "asc" or "desc"`}
	}

	body, err := p.client.request(ctx, requestOptions{
		method: "GET",
		path:   "/v1/payment",
		query: map[string]string{
			"limit":   strconv.Itoa(options.Limit),
			"page":    strconv.Itoa(options.Page),
			"sortBy":  options.SortBy,
			"orderBy": options.OrderBy,
		},
		authenticated: true,
		retryable:     true,
	})
	if err != nil {
		return PaymentPage{}, err
	}

	return parsePage(body), nil
}

func parsePage(body map[string]any) PaymentPage {
	page := PaymentPage{
		Limit:      intFrom(body["limit"]),
		Page:       intFrom(body["page"]),
		PagesCount: intFrom(body["pagesCount"]),
		Total:      intFrom(body["total"]),
	}

	if rows, ok := body["data"].([]any); ok {
		page.Items = make([]Payment, 0, len(rows))
		for _, row := range rows {
			if entry, ok := row.(map[string]any); ok {
				page.Items = append(page.Items, Payment(entry))
			}
		}
	}

	return page
}

func intFrom(value any) int {
	switch typed := value.(type) {
	case string:
		number, _ := strconv.Atoi(typed)
		return number
	case float64:
		return int(typed)
	default:
		return 0
	}
}

// requireHTTPS rejects a non-https callback URL. A signed, replayable delivery
// over plaintext is a leak and the precondition for a replay.
func requireHTTPS(field, value string) error {
	if value == "" {
		return nil
	}

	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return &ValidationError{Field: field, Message: "must be an absolute https URL"}
	}

	return nil
}
