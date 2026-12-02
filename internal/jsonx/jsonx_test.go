package jsonx

import (
	"strings"
	"testing"
)

func TestDecodeLosslessKeepsEveryDigit(t *testing.T) {
	decoded, err := DecodeLossless([]byte(`{"pay_amount":0.123456789012345678,"actually_paid":12345678901234567890,"zero":0,"negative":-1.25e-3}`))
	if err != nil {
		t.Fatalf("DecodeLossless: %v", err)
	}

	cases := map[string]string{
		"pay_amount":    "0.123456789012345678",
		"actually_paid": "12345678901234567890",
		"zero":          "0",
		"negative":      "-1.25e-3",
	}

	for key, want := range cases {
		got, _ := decoded[key].(string)
		if got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestDecodeLosslessIgnoresDigitsInsideStrings(t *testing.T) {
	decoded, err := DecodeLossless([]byte(`{"order_id":"ORDER-12345","desc":"say \"42\" now","amount":1.5}`))
	if err != nil {
		t.Fatalf("DecodeLossless: %v", err)
	}

	if decoded["order_id"] != "ORDER-12345" {
		t.Errorf("order_id = %v", decoded["order_id"])
	}
	if decoded["desc"] != `say "42" now` {
		t.Errorf("desc = %v", decoded["desc"])
	}
	if decoded["amount"] != "1.5" {
		t.Errorf("amount = %v", decoded["amount"])
	}
}

func TestDecodeLosslessNested(t *testing.T) {
	decoded, err := DecodeLossless([]byte(`{"data":[{"amount":0.1},{"amount":2}],"meta":{"total":3}}`))
	if err != nil {
		t.Fatalf("DecodeLossless: %v", err)
	}

	rows, ok := decoded["data"].([]any)
	if !ok || len(rows) != 2 {
		t.Fatalf("data = %#v", decoded["data"])
	}

	first, _ := rows[0].(map[string]any)
	if first["amount"] != "0.1" {
		t.Errorf("nested amount = %v", first["amount"])
	}

	meta, _ := decoded["meta"].(map[string]any)
	if meta["total"] != "3" {
		t.Errorf("nested total = %v", meta["total"])
	}
}

func TestDecodeLosslessRejectsBadInput(t *testing.T) {
	for _, input := range []string{"", "{", "{} garbage", "[1,2]", "null"} {
		if _, err := DecodeLossless([]byte(input)); err == nil {
			t.Errorf("%q should be rejected", input)
		}
	}
}

func TestEncodeWithExactNumbers(t *testing.T) {
	body, err := EncodeWithExactNumbers(map[string]any{
		"price_amount": "0.123456789012345678",
		"order_id":     "ORDER-49.99",
	}, []string{"price_amount"})
	if err != nil {
		t.Fatalf("EncodeWithExactNumbers: %v", err)
	}

	text := string(body)
	if !strings.Contains(text, `"price_amount":0.123456789012345678`) {
		t.Errorf("amount must be an exact JSON number: %s", text)
	}
	if strings.Contains(text, `"price_amount":"`) {
		t.Errorf("amount must not be quoted: %s", text)
	}
	if !strings.Contains(text, `"order_id":"ORDER-49.99"`) {
		t.Errorf("a lookalike value must stay a string: %s", text)
	}
}

func TestEncodeWithExactNumbersRejectsInjection(t *testing.T) {
	for _, amount := range []string{`1,"admin":true`, "1 ", "1337e0x", "02471", "", "NaN", "Infinity"} {
		_, err := EncodeWithExactNumbers(map[string]any{"price_amount": amount}, []string{"price_amount"})
		if err == nil {
			t.Errorf("%q must be rejected before it reaches the wire", amount)
		}
	}
}

func TestEncodeWithExactNumbersAcceptsIntegers(t *testing.T) {
	body, err := EncodeWithExactNumbers(map[string]any{"price_amount": 4999}, []string{"price_amount"})
	if err != nil {
		t.Fatalf("EncodeWithExactNumbers: %v", err)
	}
	if !strings.Contains(string(body), `"price_amount":4999`) {
		t.Errorf("body = %s", body)
	}
}

func TestEncodeWithExactNumbersNil(t *testing.T) {
	body, err := EncodeWithExactNumbers(nil, nil)
	if err != nil {
		t.Fatalf("EncodeWithExactNumbers: %v", err)
	}
	if string(body) != "null" {
		t.Errorf("body = %s", body)
	}
}

func FuzzDecodeLossless(f *testing.F) {
	f.Add([]byte(`{"a":1}`))
	f.Add([]byte(`{"a":"1"}`))
	f.Add([]byte(`{`))

	f.Fuzz(func(_ *testing.T, input []byte) {
		// Must never panic, whatever the server sends.
		_, _ = DecodeLossless(input)
	})
}

func TestValidDecimal(t *testing.T) {
	valid := []string{"0", "49.99", "0.123456789012345678", "-1.5", "1e-3", "12345678901234567890"}
	for _, value := range valid {
		if !ValidDecimal(value) {
			t.Errorf("%q should be a valid decimal literal", value)
		}
	}

	invalid := []string{"", " 1", "1 ", "+1", "1_000", "0x1p-2", "NaN", "Inf", "1.", ".5", "01", "--1"}
	for _, value := range invalid {
		if ValidDecimal(value) {
			t.Errorf("%q should be rejected", value)
		}
	}
}

func TestPositiveDecimal(t *testing.T) {
	positive := []string{"0.1", "1", "49.99", "1e-3"}
	for _, value := range positive {
		if !PositiveDecimal(value) {
			t.Errorf("%q should be positive", value)
		}
	}

	notPositive := []string{"0", "0.0", "0e10", "-1", "-0.5", "", "NaN"}
	for _, value := range notPositive {
		if PositiveDecimal(value) {
			t.Errorf("%q must not count as positive", value)
		}
	}
}

func TestEncodeRejectsContainers(t *testing.T) {
	_, err := EncodeWithExactNumbers(map[string]any{
		"metadata": map[string]any{"price_amount": "49.99"},
	}, []string{"price_amount"})
	if err == nil {
		t.Fatal("a nested container would make the field unquoting ambiguous")
	}
}

func TestDecodeLosslessArrays(t *testing.T) {
	decoded, err := DecodeLossless([]byte(`{"rows":[0.000000000000000001]}`))
	if err != nil {
		t.Fatalf("DecodeLossless: %v", err)
	}
	rows, _ := decoded["rows"].([]any)
	if len(rows) != 1 || rows[0] != "0.000000000000000001" {
		t.Fatalf("rows = %#v", rows)
	}
}

func TestDecodeLosslessRejectsTrailingDelimiters(t *testing.T) {
	for _, input := range []string{"{} garbage", "{}]", "{}}", "{} {}"} {
		if _, err := DecodeLossless([]byte(input)); err == nil {
			t.Errorf("%q must be rejected as trailing content", input)
		}
	}
	if _, err := DecodeLossless([]byte("{\"a\":1}\n  ")); err != nil {
		t.Errorf("trailing whitespace is valid JSON: %v", err)
	}
}
