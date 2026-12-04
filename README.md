# payzum — official Go SDK

Non-custodial crypto and stablecoin payments for Go applications. The SDK owns
the four things that break payment integrations: webhook signature
verification, exact decimal amounts, the retry policy, and the status
vocabulary.

**Docs** · https://merchant.payzum.com/docs  
**Site** · https://payzum.com  
**Agent index** · https://merchant.payzum.com/llms.txt

```bash
go get github.com/payzum-dev/payzum-go
```

Requires Go 1.22 or newer. **Zero dependencies** — stdlib only.

## Charge a customer

```go
client, err := payzum.New(os.Getenv("PAYZUM_API_KEY"))
if err != nil {
	log.Fatal(err)
}

invoice, err := client.Payments().Create(ctx, payzum.CreatePaymentParams{
	PriceAmount:    "49.99", // string: nothing is rounded on the way in
	PriceCurrency:  "usd",
	PayCurrency:    "all", // the buyer picks the coin on the hosted checkout
	OrderID:        "ORDER-12345",
	IPNCallbackURL: "https://shop.example/webhooks/payzum",
	SuccessURL:     "https://shop.example/thanks",
	CancelURL:      "https://shop.example/cart",
	IdempotencyKey: "ORDER-12345",
})
if err != nil {
	log.Fatal(err)
}

// A draft created with pay_currency "all" always carries a checkout URL. If the
// gateway has no checkout base configured, Create returns ErrNoInvoiceURL with
// the invoice, so the draft can still be read by payment_id.
http.Redirect(w, r, invoice.String("invoice_url"), http.StatusSeeOther)
```

Always send an `IdempotencyKey`: without one the SDK refuses to retry a create,
because a blind retry can mint a second real invoice and charge twice.

## Get notified when it's paid

```go
const maxWebhookBytes = 1 << 20 // real deliveries are a few kilobytes

func webhook(w http.ResponseWriter, r *http.Request) {
	// Cap the unauthenticated body before reading it: the signature is checked
	// after the bytes are buffered.
	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	verifier, err := client.Webhooks(os.Getenv("PAYZUM_WEBHOOK_SECRET"))
	if err != nil {
		http.Error(w, "server misconfigured", http.StatusInternalServerError)
		return
	}

	payload, err := verifier.VerifyPaymentIPN(raw, r.Header) // RAW bytes; never re-serialise
	if err != nil {
		var signatureErr *webhooks.Error
		if errors.As(err, &signatureErr) && signatureErr.Reason == webhooks.ReasonMalformedPayload {
			http.Error(w, "malformed", http.StatusBadRequest)
			return
		}
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}

	// Deduplicate on the id INSIDE the signed body, never on the header: the
	// header is not covered by the HMAC, so a captured delivery could be
	// replayed with a fresh one.
	eventID := webhooks.EventIDFromPayload(payload)
	if seen(eventID) {
		w.WriteHeader(http.StatusOK)
		return
	}

	rawStatus, _ := payload["payment_status"].(string)
	status, err := payzum.FromMerchant(rawStatus)
	if err != nil {
		http.Error(w, "unknown status", http.StatusBadRequest)
		return
	}

	if status.IsPaid() {
		// Fulfil here — never from the buyer's browser return.
	}

	w.WriteHeader(http.StatusOK)
}
```

`VerifyPaymentIPN` and `VerifyMassPayout` reject a delivery whose
`x-payzum-event-id` header disagrees with the signed id, so a captured body
cannot be replayed with a new one.

The order is fulfilled **from the signed notification, never from the buyer's
return**. A closed tab must not lose a paid order.

## Statuses

| Merchant (`payment_status`) | Buyer (`status`) |
|---|---|
| `waiting` | `pending` |
| `partially_paid` | `partial` |
| `finished` | `paid`, **`overpaid`** |
| `expired` | `expired` |
| `failed` | `cancelled` |

`finished` is the only status that means paid in full. `FromMerchant` and
`FromBuyer` return `*UnknownStatusError` for anything else instead of guessing —
a new value from the API must never be treated as paid.

Five IPN event types exist, and two of them are security-relevant:
`wrong_token_received` and `suspicious_token_received`. An integration that
handles only `invoice.paid`/`invoice.expired` drops them silently.

## Errors

Branch on the code, never on the message.

```go
_, err := client.Payments().Get(ctx, "pzi_…")
if errors.Is(err, payzum.CodePaymentNotFound) {
	// 404
}

var apiErr *payzum.APIError
if errors.As(err, &apiErr) && apiErr.IsRetryable() {
	// RATE_LIMIT_EXCEEDED, INTERNAL_ERROR or RATE_PROVIDER_DOWN
}

var transportErr *payzum.TransportError
if errors.As(err, &transportErr) {
	// No HTTP response at all: DNS, TLS, timeout, reset. The server's state is
	// unknown, which is why a create is not retried after one unless it carried
	// an Idempotency-Key.
}
```

Exactly three of the sixteen codes are retryable, and `QUOTA_EXCEEDED` — which
arrives as a 429 — is deliberately not one of them: it means too many invoices
are open, so retrying makes it worse.

`List` validates `limit` (1–100), `page`, `sortBy` and `orderBy` locally, because
the server silently falls back to `created_at` for anything it does not
recognise.

## Amounts are exact

Every monetary field decodes to its exact source text, never a float:

```go
invoice, _ := client.Payments().Get(ctx, "pzi_…")
amount, ok := invoice.Number("pay_amount")
fmt.Println(amount) // "0.123456789012345678"
```

Outbound, `price_amount` reaches the API as a JSON **number** with every digit
you supplied, because the SDK encodes it as a string and removes only the quotes
around that field. The validator uses the same grammar: `NaN`, `Inf`,
`0x1p-2` and `1_000` are rejected before anything is sent.

The buyer surface is the exact source for a settled amount:

```go
status, _ := client.Invoices().Status(ctx, "pzi_…")
fmt.Println(status.PayAmount, status.AmountReceived) // decimal strings
```

The ceiling worth knowing: the gateway itself casts to double before
serialising, so the merchant surface may already have lost digits upstream.

## Testing your integration

- `NewSandbox(key)` points at `https://staging.payzum.com`, which has isolated
  data and **separate API keys**.
- Unit tests: implement `payzum.Transport` with a fake, and pass
  `WithSleeper(func(context.Context, time.Duration) error)` so backoff is
  asserted instead of slept.
- Contract tests: `github.com/payzum-dev/payzum-conformance` runs this SDK
  against a real HTTPS fake API and compares it with the other languages.

MIT licensed. See `llms.txt` for the one-page summary agents read first.
