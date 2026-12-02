// Package jsonx is JSON handling that does not silently round money.
//
// The payments surface returns monetary fields as JSON numbers, frozen for
// NowPayments compatibility. Go's default decode into float64 turns
// 0.123456789012345678 into 0.12345678901234568 with no error — the same
// silent loss every other Payzum SDK exists to prevent. DecodeLossless keeps
// every number as its exact source text instead.
package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// decimalLiteral is a JSON number that can be emitted unquoted without any
// chance of producing invalid JSON or injecting structure: no sign prefix other
// than '-', no whitespace, no underscores, no hex floats, no leading zeros.
var decimalLiteral = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// ValidDecimal reports whether the string is a plain JSON number literal.
//
// It exists so the SDK validates amounts with exactly the grammar the encoder
// emits, instead of accepting everything strconv.ParseFloat accepts (NaN, Inf,
// 0x1p-2, 1_000, +1).
func ValidDecimal(value string) bool {
	return decimalLiteral.MatchString(value)
}

// PositiveDecimal reports whether the string is a decimal literal greater than
// zero, without parsing it as a float.
//
// Only the mantissa counts: "0e10" is zero, and its exponent digit must not be
// mistaken for a significant one.
func PositiveDecimal(value string) bool {
	if !ValidDecimal(value) {
		return false
	}

	if value[0] == '-' {
		return false
	}

	mantissa := value
	if index := strings.IndexAny(value, "eE"); index >= 0 {
		mantissa = value[:index]
	}

	for i := 0; i < len(mantissa); i++ {
		switch mantissa[i] {
		case '1', '2', '3', '4', '5', '6', '7', '8', '9':
			return true
		}
	}

	return false
}

// DecodeLossless decodes JSON with every number preserved as its exact decimal
// string.
//
// Worth being honest about the ceiling: the gateway itself casts these values to
// double before serialising, so digits may already be lost upstream. What this
// buys is that the SDK adds no further loss and hands back exactly what the
// server sent. For genuinely exact amounts, read the buyer surface
// (GET /v1/invoices/{id}/status), whose amounts are decimal strings end to end.
func DecodeLossless(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("malformed JSON in API response: %w", err)
	}

	// Reject trailing content: "{} garbage" must not decode as an empty object.
	// decoder.More() is not enough — it reports false for a stray "]" or "}" —
	// so require the stream to be exhausted.
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("malformed JSON in API response: trailing content")
	}

	object, ok := convert(decoded).(map[string]any)
	if !ok {
		return nil, fmt.Errorf("malformed JSON in API response: expected an object")
	}

	return object, nil
}

// convert walks the decoded tree and replaces json.Number with its literal text.
func convert(value any) any {
	switch typed := value.(type) {
	case json.Number:
		return typed.String()
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = convert(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = convert(item)
		}
		return out
	default:
		return value
	}
}

// EncodeWithExactNumbers encodes payload, emitting the named fields as JSON
// numbers without ever turning them into a float.
//
// The outbound mirror of DecodeLossless, and just as necessary: the API types
// price_amount as a JSON number, so it cannot be sent as a string — but casting
// "0.123456789012345678" to float64 to satisfy that produces
// 0.12345678901234568 on the wire. Encoding with the amount as a string and
// then removing the quotes around exactly those fields keeps every digit.
//
// The payload must be flat: a nested object containing a lookalike key would
// otherwise be the first match for the replacement. Callers in this SDK only
// ever send flat maps, and the guard below makes that a checked invariant
// rather than a convention.
func EncodeWithExactNumbers(payload map[string]any, numericFields []string) ([]byte, error) {
	if payload == nil {
		return []byte("null"), nil
	}

	for key, value := range payload {
		switch value.(type) {
		case map[string]any, []any:
			return nil, fmt.Errorf("%w: field %q is a container", ErrUnencodablePayload, key)
		}
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("could not encode request body: %w", err)
	}

	text := string(encoded)

	for _, field := range numericFields {
		value, ok := payload[field]
		if !ok {
			continue
		}

		literal, ok := value.(string)
		if !ok {
			// Already a number: leave it alone.
			continue
		}

		if !decimalLiteral.MatchString(literal) {
			return nil, &ErrInvalidAmount{Field: field, Value: literal}
		}

		key, err := json.Marshal(field)
		if err != nil {
			return nil, err
		}

		quotedValue, err := json.Marshal(literal)
		if err != nil {
			return nil, err
		}

		// Anchored on the encoded key so a lookalike value elsewhere cannot match.
		text = strings.Replace(text, string(key)+":"+string(quotedValue), string(key)+":"+literal, 1)
	}

	return []byte(text), nil
}

// ErrUnencodablePayload means a nested value reached the encoder. The SDK never
// sends one, and allowing it would make the field unquoting ambiguous.
var ErrUnencodablePayload = errors.New("unencodable payload")

// ErrInvalidAmount reports a value that cannot be emitted as a JSON number.
type ErrInvalidAmount struct {
	Field string
	Value string
}

func (e *ErrInvalidAmount) Error() string {
	return fmt.Sprintf(
		"%s must be a plain decimal number (no sign prefix other than '-', no spaces, no exponent unless valid); got %q",
		e.Field, e.Value,
	)
}
