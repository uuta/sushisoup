package reviewprotocol

import (
	"errors"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestFindingIdentityAndRepresentative(t *testing.T) {
	a := pyjson.O("id", "a", "title", "\x1cStraße ﬁle İ Σ\u3000", "description", "description", "location", "file:1", "severity", "medium", "evidence", "proof", "contract", "requirement")
	b := a.Copy()
	b.Set("id", "b")
	b.Set("severity", "high")
	b.Set("title", "STRASSE FILE i\u0307 σ")
	id, err := FindingCandidateID(a)
	if err != nil {
		t.Fatal(err)
	}
	other, err := FindingCandidateID(b)
	if err != nil || id != other {
		t.Fatal("casefold/strip identity mismatch", err)
	}
	hashA, _ := FindingSHA256(a)
	hashB, _ := FindingSHA256(b)
	if hashA == hashB {
		t.Error("finding hashes lost IDs/severity")
	}
	lenses := pyjson.O("correctness", pyjson.O("must_fix", []any{a}, "optional", []any{}), "requirements", pyjson.O("must_fix", []any{b}, "optional", []any{}))
	candidates, err := ManagerCandidates(lenses)
	if err != nil || len(candidates) != 1 {
		t.Fatal(candidates, err)
	}
	c := candidates[0].(*pyjson.Object)
	if c.Get("finding") != a || !pyjson.Equal(c.Get("source_lenses"), []any{"correctness", "requirements"}) {
		t.Error("representative did not retain completion order")
	}
	for _, tc := range []struct {
		finding any
		class   string
	}{{"wrong", "TypeError"}, {pyjson.O("title", "incomplete"), "KeyError"}} {
		_, err := FindingCandidateID(tc.finding)
		var typed *Error
		if !errors.As(err, &typed) || typed.Class != tc.class {
			t.Errorf("%v: %v", tc.finding, err)
		}
	}
}
