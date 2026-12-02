package payzum

import (
	"context"
	"errors"
	"net/url"
	"regexp"
)

// invoiceIDPattern is the shape of a Payzum payment id. Checking locally turns
// a typo into an immediate error instead of a 404 round trip.
var invoiceIDPattern = regexp.MustCompile(`^pzi_[a-z0-9]{24,32}$`)

// Invoices is the buyer surface. Its amounts are decimal strings end to end,
// which is what makes it the exact source for a settled amount.
type Invoices struct {
	client *Client
}

// InvoiceStatus is the buyer-surface view of an invoice.
//
// The buyer surface is camelCase on the wire, unlike the merchant surface, and
// its amounts are decimal strings — which is the whole reason to read it.
type InvoiceStatus struct {
	ID              string
	Status          Status
	PayAddress      string
	PayAmount       string
	PayCurrency     string
	PriceAmount     string
	PriceCurrency   string
	AmountReceived  string
	AmountRemaining string
	ExpiresAt       string
	PaidAt          string
	Raw             map[string]any
}

// Status reads GET /v1/invoices/{id}/status. Unauthenticated on the API.
func (i *Invoices) Status(ctx context.Context, paymentID string) (*InvoiceStatus, error) {
	if !invoiceIDPattern.MatchString(paymentID) {
		return nil, &ValidationError{
			Field:   "paymentID",
			Message: `must look like "pzi_" followed by 24-32 lowercase alphanumerics`,
		}
	}

	body, err := i.client.request(ctx, requestOptions{
		method:        "GET",
		path:          "/v1/invoices/" + url.PathEscape(paymentID) + "/status",
		authenticated: false,
		retryable:     true,
	})
	if err != nil {
		return nil, err
	}

	rawStatus, _ := body["status"].(string)
	canonical, err := FromBuyer(rawStatus)
	if err != nil {
		// A new vocabulary is a server change, not a caller mistake: report it as
		// such, with the body attached, so it is diagnosable.
		var unknown *UnknownStatusError
		if errors.As(err, &unknown) {
			unknown.StatusCode = 200
			unknown.Body = body
		}
		return nil, err
	}

	id := asString(body["id"])
	if id == "" {
		id = paymentID
	}

	return &InvoiceStatus{
		ID:              id,
		Status:          canonical,
		PayAddress:      asString(body["payAddress"]),
		PayAmount:       asString(body["payAmount"]),
		PayCurrency:     asString(body["payCurrency"]),
		PriceAmount:     asString(body["priceAmount"]),
		PriceCurrency:   asString(body["priceCurrency"]),
		AmountReceived:  asString(body["amountReceived"]),
		AmountRemaining: asString(body["amountRemaining"]),
		ExpiresAt:       asString(body["expiresAt"]),
		PaidAt:          asString(body["paidAt"]),
		Raw:             body,
	}, nil
}
