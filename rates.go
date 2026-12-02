package payzum

import "context"

// Rates exposes the public estimate and minimum-amount endpoints.
type Rates struct {
	client *Client
}

// Estimate converts an amount between two currencies.
//
// The response carries estimated_amount, and also min_amount_usd and
// below_minimum.
func (r *Rates) Estimate(ctx context.Context, amount, from, to string) (map[string]any, error) {
	if err := requirePositiveAmount("amount", amount); err != nil {
		return nil, err
	}

	if from == "" || to == "" {
		return nil, &ValidationError{Field: "currency", Message: "from and to are required"}
	}

	return r.client.request(ctx, requestOptions{
		method: "GET",
		path:   "/v1/estimate",
		query: map[string]string{
			"amount":        amount,
			"currency_from": from,
			"currency_to":   to,
		},
		authenticated: false,
		retryable:     true,
	})
}

// MinAmount returns the minimum amount for a currency pair.
//
// The endpoint ignores the network — `eth` reports the mainnet minimum even when
// the cheapest chain is 20x lower — so treat it as a floor, not a guarantee.
func (r *Rates) MinAmount(ctx context.Context, from, to string) (map[string]any, error) {
	if from == "" || to == "" {
		return nil, &ValidationError{Field: "currency", Message: "from and to are required"}
	}

	return r.client.request(ctx, requestOptions{
		method: "GET",
		path:   "/v1/min-amount",
		query: map[string]string{
			"currency_from": from,
			"currency_to":   to,
		},
		authenticated: false,
		retryable:     true,
	})
}
