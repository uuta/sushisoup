package pyjson

import (
	"strings"
	"testing"
)

func TestEvidenceBoundary(t *testing.T) {
	for _, input := range []string{`{"n":NaN}`, `{"n":Infinity}`, `{"n":-Infinity}`, `{"n":1e400}`} {
		value, e := DecodeWithOptions([]byte(input), DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
		if e != nil {
			t.Fatal(e)
		}
		if _, e = EncodeEvidence(value, Canonical); e != nil {
			t.Fatal(e)
		}
		if _, e = Encode(value, Canonical); e == nil {
			t.Fatalf("review encoding accepted %s", input)
		}
		if _, e = Decode([]byte(input)); e == nil {
			t.Fatalf("review decoding accepted %s", input)
		}
	}
	for _, input := range []string{`{"n":"\ud800"}`, "{\"n\":\"\xff\"}"} {
		value, e := DecodeWithOptions([]byte(input), DecodeOptions{Evidence: true})
		if e != nil {
			t.Fatalf("syntax rejected %q", input)
		}
		if _, e = EncodeEvidence(value, Canonical); e == nil {
			t.Fatalf("encoding accepted %q", input)
		}
	}
	for _, n := range []int{4300, 4301} {
		input := strings.Repeat("9", n)
		_, e := DecodeWithOptions([]byte(input), DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
		if (e == nil) != (n == 4300) {
			t.Fatalf("integer limit %d: %v", n, e)
		}
	}
}
func TestASCIIIndented(t *testing.T) {
	got, e := Encode(O("model", "日本", "items", []any{1, 2}), ASCIIIndent)
	want := "{\n  \"model\": \"\\u65e5\\u672c\",\n  \"items\": [\n    1,\n    2\n  ]\n}"
	if e != nil || string(got) != want {
		t.Fatalf("%s %v", got, e)
	}
}

func TestEvidenceNonfiniteTokenBoundaries(t *testing.T) {
	for _, input := range []string{"-NaN", "1NaN", "NaN1", "Infinity0", "1Infinity", "-Infinity0", "[NaN Infinity]"} {
		if _, e := DecodeWithOptions([]byte(input), DecodeOptions{Evidence: true}); e == nil {
			t.Errorf("accepted malformed JSON %q", input)
		}
	}
	for _, input := range []string{"NaN", "[NaN,Infinity,-Infinity]", "{\"x\": -Infinity}", " [ NaN ] "} {
		if _, e := DecodeWithOptions([]byte(input), DecodeOptions{Evidence: true}); e != nil {
			t.Errorf("rejected valid Python JSON %q: %v", input, e)
		}
	}
}
