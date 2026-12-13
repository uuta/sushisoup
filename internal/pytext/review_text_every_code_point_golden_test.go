package pytext_test

import (
	"strconv"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/rangetable"
)

func TestReviewTextEveryCodePointGolden(t *testing.T) {
	const name = "review_text_every_code_point_golden_test-1"
	value, err := pyjson.Decode([]byte(readGolden(t, name+"-folds")))
	if err != nil {
		t.Fatal(err)
	}
	data := value.(*pyjson.Object)
	if data.Get("version") != "16.0.0" {
		t.Fatalf("expected Python Unicode 16.0.0; got %v", data.Get("version"))
	}
	assertCharacterTableGolden(t, name, data)
	folds := data.Get("folds").(*pyjson.Object)
	assigned := rangetable.Assigned(cases.UnicodeVersion)
	if assigned == nil {
		t.Fatal("x/text assignment table unavailable")
	}
	allowed := 0
	for cp := 0; cp < 0x110000; cp++ {
		r := rune(cp)
		expected, changed := folds.Lookup(strconv.Itoa(cp))
		if !utf8.ValidRune(r) {
			if changed {
				t.Fatalf("surrogate U+%04X unexpectedly folds", cp)
			}
			continue
		}
		if !changed {
			expected = string(r)
		}
		if pytext.Fold(string(r)) != expected {
			// Preserve the old comparison's allowance for characters unassigned in
			// x/text's older Unicode tables. Word/space membership has no allowance.
			if !unicode.Is(assigned, r) {
				allowed++
				continue
			}
			t.Errorf("assigned code point U+%04X: fold=%q, want %q", cp, pytext.Fold(string(r)), expected)
		}
	}
	t.Logf("x/text Unicode %s: %d allowed unassigned fold differences", cases.UnicodeVersion, allowed)
}
