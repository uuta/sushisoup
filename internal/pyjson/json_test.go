package pyjson

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
)

func TestOrderedNumbers(t *testing.T) {
	v, err := Decode([]byte(`{"z":1,"a":123456789012345678901234567890,"z":1.0}`))
	if err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[Mode]string{Canonical: `{"a":123456789012345678901234567890,"z":1.0}`, Unicode: `{"z": 1.0, "a": 123456789012345678901234567890}`, Indent: "{\n  \"z\": 1.0,\n  \"a\": 123456789012345678901234567890\n}"} {
		raw, e := Encode(v, mode)
		if e != nil || string(raw) != want {
			t.Errorf("mode %d: %s, %v", mode, raw, e)
		}
	}
	if !Equal(O("a", true, "b", []any{1.0}), O("b", []any{json.Number("1")}, "a", 1)) {
		t.Error("Python numeric/object equality")
	}
	if Equal(json.Number("9007199254740993"), float64(9007199254740992)) {
		t.Error("large integer rounded during equality")
	}
	if !Equal(O("values", []string{"a"}), map[string]any{"values": []any{"a"}}) {
		t.Error("native construction and decoded values differ")
	}
}
func TestStrings(t *testing.T) {
	s := "\x00\x1f\b\f\n\r\t\"\\\x7f\u2028\u2029😀"
	for mode, want := range map[Mode]string{ASCII: `"\u0000\u001f\b\f\n\r\t\"\\\u007f\u2028\u2029\ud83d\ude00"`, Unicode: "\"\\u0000\\u001f\\b\\f\\n\\r\\t\\\"\\\\\x7f\u2028\u2029😀\""} {
		raw, e := Encode(s, mode)
		if e != nil || string(raw) != want {
			t.Errorf("mode %d: %q, %v", mode, raw, e)
		}
	}
	for _, raw := range [][]byte{{'"', 255, '"'}, {'"', 0xe3, 0x81, '"'}, {'"', 0xed, 0xa0, 0x80, '"'}} {
		if _, err := Decode(raw); !errors.Is(err, ErrUTF8) {
			t.Errorf("accepted invalid UTF-8: %x", raw)
		}
	}
	for _, raw := range []string{`"\ud800"`, `"\udc00"`} {
		if _, err := Decode([]byte(raw)); !errors.Is(err, ErrSurrogate) {
			t.Errorf("accepted surrogate: %s", raw)
		}
	}
	for _, raw := range []string{`"\\ud800"`, `"\ud83d\ude00"`} {
		if _, err := Decode([]byte(raw)); err != nil {
			t.Errorf("rejected valid string %s: %v", raw, err)
		}
	}
}
func TestFloatRepresentation(t *testing.T) {
	for _, tc := range []struct {
		value float64
		want  string
	}{{1, "1.0"}, {1e16, "1e+16"}, {1e-5, "1e-05"}, {0.1, "0.1"}, {1234567, "1234567.0"}, {1e15, "1000000000000000.0"}, {math.Copysign(0, -1), "-0.0"}, {math.SmallestNonzeroFloat64, "5e-324"}, {math.MaxFloat64, "1.7976931348623157e+308"}} {
		if got := Float(tc.value); got != tc.want {
			t.Errorf("%v: want %s got %s", tc.value, tc.want, got)
		}
	}
}
