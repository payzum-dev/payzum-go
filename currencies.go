package payzum

import (
	"context"
	"slices"
	"sync"
)

// Currency is one (asset, chain) pair from currencies_detailed.
//
// Always read the detailed form. The flat `currencies` array loses the chain, so
// `eth` appears four times — Arbitrum, Base, Ethereum, Optimism — with no way to
// tell them apart. It is kept only for backwards compatibility.
//
// Field names follow the API's currencies_detailed schema: code, symbol, chain,
// standard, contract_address, decimals, min_amount_usd.
type Currency struct {
	Code            string `json:"code"`
	Symbol          string `json:"symbol"`
	Network         string `json:"chain"`
	Standard        string `json:"standard"`
	MinAmountUSD    string `json:"min_amount_usd"`
	Decimals        string `json:"decimals"`
	ContractAddress string `json:"contract_address"`
}

// Currencies is the platform-wide catalogue.
//
// It is not a merchant's allowlist: no endpoint exposes that outside a draft, so
// an integration must not build its own coin picker from this list.
type Currencies struct {
	client *Client

	mu     sync.Mutex
	cached []Currency
	loaded bool
}

// List returns the catalogue, cached for the life of the client.
//
// The returned slice is a copy: mutating it cannot corrupt the cache or race
// with another goroutine.
func (c *Currencies) List(ctx context.Context) ([]Currency, error) {
	c.mu.Lock()
	loaded, cached := c.loaded, c.cached
	c.mu.Unlock()

	if loaded {
		return slices.Clone(cached), nil
	}

	body, err := c.client.request(ctx, requestOptions{
		method:        "GET",
		path:          "/v1/currencies",
		authenticated: false,
		retryable:     true,
	})
	if err != nil {
		return nil, err
	}

	currencies := parseCurrencies(body)

	c.mu.Lock()
	c.cached = currencies
	c.loaded = true
	c.mu.Unlock()

	return slices.Clone(currencies), nil
}

func parseCurrencies(body map[string]any) []Currency {
	raw, _ := body["currencies_detailed"].([]any)
	currencies := make([]Currency, 0, len(raw))

	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		currencies = append(currencies, Currency{
			Code:            asString(entry["code"]),
			Symbol:          asString(entry["symbol"]),
			Network:         asString(entry["chain"]),
			Standard:        asString(entry["standard"]),
			MinAmountUSD:    asString(entry["min_amount_usd"]),
			Decimals:        asString(entry["decimals"]),
			ContractAddress: asString(entry["contract_address"]),
		})
	}

	return currencies
}

// Find returns the entry for an exact code.
//
// A value, not a pointer: the cache is shared, and handing out an interior
// pointer would let a caller mutate it under another goroutine.
func (c *Currencies) Find(ctx context.Context, code string) (Currency, bool, error) {
	currencies, err := c.List(ctx)
	if err != nil {
		return Currency{}, false, err
	}

	for _, currency := range currencies {
		if currency.Code == code {
			return currency, true, nil
		}
	}

	return Currency{}, false, nil
}

// OnChain returns every asset the catalogue lists on a chain.
func (c *Currencies) OnChain(ctx context.Context, network string) ([]Currency, error) {
	currencies, err := c.List(ctx)
	if err != nil {
		return nil, err
	}

	matches := make([]Currency, 0)
	for _, currency := range currencies {
		if currency.Network == network {
			matches = append(matches, currency)
		}
	}

	return matches, nil
}

// Invalidate drops the cache, so the next List fetches again.
func (c *Currencies) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached = nil
	c.loaded = false
}

func asString(value any) string {
	text, _ := value.(string)
	return text
}
