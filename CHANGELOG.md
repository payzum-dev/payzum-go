# Changelog

All notable changes to the Payzum Go SDK are documented here.
This project follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/)
and [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.1.1] — 2026-12-07

### Changed
- The README links the documentation, the site and the agent index
  (`llms.txt`), so the pkg.go.dev page carries them. Nothing in the library
  changed.

## [0.1.0] — 2026-12-02

### Added
- `Payzum` client with production and staging environments, injectable
  transport and sleeper, and a per-request timeout.
- `Payments` (`Create`, `Get`, `List`), `Invoices.Status`, `Currencies`
  (`List`, `Find`, `OnChain`, cached), `Rates` (`Estimate`, `MinAmount`) and
  `Health`.
- `webhooks.Verifier` for the three signature families, with the shared
  vector corpus in `testdata/`.
- Exact decimal handling in both directions: no amount ever passes through a
  float.
- Retry policy matching the API: three retryable codes, `Retry-After` honoured,
  creates never retried without an Idempotency-Key, and a 60-second
  consistency-window floor when one is supplied.
- `webhooks.EventIDFromPayload`, the signed deduplication id. `VerifyPaymentIPN`
  and `VerifyMassPayout` reject a delivery whose unsigned `x-payzum-event-id`
  header disagrees with the signed id; `Verifier.EventID` (header) is
  deprecated.
- Fuzz targets for the webhook verifier and the lossless decoder.
- Conformance runner in `payzum-conformance` covering 49 contract checks.
