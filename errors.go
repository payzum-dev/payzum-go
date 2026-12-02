package payzum

import (
	"fmt"
	"strconv"
	"strings"
)

// ErrorCode is one of the 16 codes the API emits.
//
// Branch on the code, never on the message: message text changes between
// releases.
type ErrorCode string

// The sixteen documented codes.
const (
	CodeAPIKeyMissing            ErrorCode = "API_KEY_MISSING"
	CodeAPIKeyMalformed          ErrorCode = "API_KEY_MALFORMED" //nolint:gosec // G101: an error code name, not a credential
	CodeAPIKeyNotFound           ErrorCode = "API_KEY_NOT_FOUND" //nolint:gosec // G101: an error code name, not a credential
	CodeMerchantSuspended        ErrorCode = "MERCHANT_SUSPENDED"
	CodeRateLimitExceeded        ErrorCode = "RATE_LIMIT_EXCEEDED"
	CodeInvalidRequest           ErrorCode = "INVALID_REQUEST"
	CodeCurrencyNotSupported     ErrorCode = "CURRENCY_NOT_SUPPORTED"
	CodeRateProviderDown         ErrorCode = "RATE_PROVIDER_DOWN"
	CodeQuotaExceeded            ErrorCode = "QUOTA_EXCEEDED"
	CodePaymentNotFound          ErrorCode = "PAYMENT_NOT_FOUND"
	CodeInternalError            ErrorCode = "INTERNAL_ERROR"
	CodeAmountBelowMinimum       ErrorCode = "AMOUNT_BELOW_MINIMUM"
	CodeNoEligibleCurrencies     ErrorCode = "NO_ELIGIBLE_CURRENCIES"
	CodeRangeTooLarge            ErrorCode = "RANGE_TOO_LARGE"
	CodeExportHistoryUnavailable ErrorCode = "EXPORT_HISTORY_UNAVAILABLE"
	CodeReportNotFound           ErrorCode = "REPORT_NOT_FOUND"
)

var errorCodes = [...]ErrorCode{
	CodeAPIKeyMissing, CodeAPIKeyMalformed, CodeAPIKeyNotFound, CodeMerchantSuspended,
	CodeRateLimitExceeded, CodeInvalidRequest, CodeCurrencyNotSupported, CodeRateProviderDown,
	CodeQuotaExceeded, CodePaymentNotFound, CodeInternalError, CodeAmountBelowMinimum,
	CodeNoEligibleCurrencies, CodeRangeTooLarge, CodeExportHistoryUnavailable, CodeReportNotFound,
}

// ErrorCodes returns the sixteen documented codes. A copy, so a caller cannot
// change the SDK's own validation by mutating it.
func ErrorCodes() []ErrorCode {
	out := make([]ErrorCode, len(errorCodes))
	copy(out, errorCodes[:])
	return out
}

// IsRetryable reports whether retrying this code is sane.
//
// Only three are worth retrying. QuotaExceeded is deliberately excluded even
// though it arrives as a 429: it means too many invoices are open at once, so
// retrying makes it worse, not better.
func (c ErrorCode) IsRetryable() bool {
	switch c {
	case CodeRateLimitExceeded, CodeInternalError, CodeRateProviderDown:
		return true
	default:
		return false
	}
}

// Error makes an ErrorCode usable as a sentinel with errors.Is:
//
//	if errors.Is(err, payzum.CodePaymentNotFound) { ... }
func (c ErrorCode) Error() string { return string(c) }

// APIError is a structured error returned by the API.
//
// The canonical envelope is {statusCode, code, message}. The buyer surface
// adds a legacy `error` slug additively; it is exposed but branching on Code is
// preferred.
type APIError struct {
	StatusCode int
	// Code is always the raw wire value, even when the API adds a new one.
	Code string
	// Known is the typed code, or "" when the API returned something new.
	Known   ErrorCode
	Message string
	// LegacySlug is the buyer surface's `error` field, when present.
	LegacySlug string
	// RetryAfterSeconds is what the server asked us to wait, or 0.
	RetryAfterSeconds int
	// HasRetryAfter distinguishes "Retry-After: 0" from no header at all.
	HasRetryAfter bool
}

func (e *APIError) Error() string {
	return fmt.Sprintf("payzum: %d %s: %s", e.StatusCode, e.Code, e.Message)
}

// IsRetryable reports whether the client may retry this error.
func (e *APIError) IsRetryable() bool {
	return e.Known.IsRetryable()
}

// Is lets callers match on a sentinel code with errors.Is.
func (e *APIError) Is(target error) bool {
	code, ok := target.(ErrorCode)
	if !ok {
		return false
	}
	return e.Known == code
}

func knownCode(raw string) ErrorCode {
	for _, code := range errorCodes {
		if string(code) == raw {
			return code
		}
	}
	return ""
}

// TransportError means no HTTP response came back at all: DNS, TLS, timeout,
// reset. The server's state is unknown, which is why the client treats it
// differently from an API error — for invoice creation it is usually unsafe to
// retry.
type TransportError struct {
	Op  string
	Err error
}

func (e *TransportError) Error() string {
	if e.Op == "" {
		return "payzum: transport failure: " + e.Err.Error()
	}
	return "payzum: " + e.Op + ": " + e.Err.Error()
}

// Unwrap exposes the underlying network error.
func (e *TransportError) Unwrap() error { return e.Err }

// ValidationError is raised locally, before any network call, when the caller
// supplied input the API would reject. Catching it here saves a round trip and
// names the problem plainly.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Field == "" {
		return "payzum: " + e.Message
	}
	return "payzum: " + e.Field + ": " + e.Message
}

// UnknownStatusError means the API sent a status this SDK version does not
// know. It is deliberately not a ValidationError: the caller's input is fine,
// the server's vocabulary changed, and guessing would be worse than failing.
type UnknownStatusError struct {
	Surface    string
	Value      string
	StatusCode int
	Body       map[string]any
}

func (e *UnknownStatusError) Error() string {
	return fmt.Sprintf(
		"payzum: unknown %s status %q; expected one of waiting, partially_paid, finished, expired, failed",
		e.Surface, e.Value,
	)
}

func parseSeconds(value string) (int, bool) {
	seconds, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || seconds < 0 {
		return 0, false
	}
	return seconds, true
}
