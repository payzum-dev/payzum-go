# Contributing

Thanks for taking the time to contribute.

## Before you open a pull request

```bash
gofmt -l .            # must print nothing
go vet ./...
go test -race -shuffle=on ./...
go test -run '^$' -fuzz FuzzVerifyPaymentIPN -fuzztime 10s ./webhooks
```

CI runs the same commands on the two supported Go versions, plus
`golangci-lint`, `govulncheck`, `staticcheck` and the cross-language
conformance suite.

## What will be rejected

- A monetary value that passes through `float32`/`float64`.
- A webhook verifier that returns a bool instead of an error.
- A new retry path without the idempotency guard.
- A new dependency. This SDK is stdlib-only on purpose: it is a supply-chain
  surface for every merchant that imports it.

## Commits

Conventional commits (`feat:`, `fix:`, `docs:`), one logical change per commit.
