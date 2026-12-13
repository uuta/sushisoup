package reviewprotocol

import (
	"errors"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
)

func cleanManager() *pyjson.Object {
	return pyjson.O("status", "clean", "must_fix", []any{}, "optional", []any{}, "verification", []any{}, "summary", "No findings.", "blocker_kind", nil, "protocol", ManagerProtocol, "triage_owner", "serial_manager", "dispositions", []any{})
}
func fixtureFinding() *pyjson.Object {
	return pyjson.O("id", "f1", "title", "Title", "description", "Description", "location", "file:1", "severity", "high", "evidence", "Evidence", "contract", "Contract")
}
func dispositionFor(f *pyjson.Object, kind string, index any) *pyjson.Object {
	id, _ := FindingCandidateID(f)
	return pyjson.O("candidate_id", id, "source_lenses", []any{"requirements"}, "disposition", kind, "reason", "Concrete reason", "result_finding_index", index)
}
func candidateFor(f *pyjson.Object) []any {
	id, _ := FindingCandidateID(f)
	return []any{pyjson.O("candidate_id", id, "source_lenses", []any{"requirements"}, "finding", f)}
}

func TestManagerDispositionCoverage(t *testing.T) {
	f := fixtureFinding()
	candidates := candidateFor(f)
	for _, tc := range []struct {
		name   string
		mutate func(*pyjson.Object)
		valid  bool
	}{
		{"accepted", func(d *pyjson.Object) {}, true},
		{"missing disposition", func(d *pyjson.Object) { d.Set("dispositions", []any{}) }, false},
		{"duplicate disposition", func(d *pyjson.Object) {
			d.Set("dispositions", []any{dispositionFor(f, "accepted_must_fix", 0), dispositionFor(f, "accepted_must_fix", 0)})
		}, false},
		{"boolean index", func(d *pyjson.Object) { d.Set("dispositions", []any{dispositionFor(f, "accepted_must_fix", false)}) }, false},
		{"summary restatement", func(d *pyjson.Object) { d.Set("summary", "accepted f1") }, false},
		{"Unicode summary boundary", func(d *pyjson.Object) { d.Set("summary", "accepted 本f1") }, true},
		{"unbound result", func(d *pyjson.Object) { d.Set("optional", []any{f}) }, false},
		{"unsorted lenses", func(d *pyjson.Object) {
			p := dispositionFor(f, "accepted_must_fix", 0)
			p.Set("source_lenses", []any{"security", "requirements"})
			d.Set("dispositions", []any{p})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := cleanManager()
			d.Set("status", "fix_required")
			d.Set("must_fix", []any{f})
			d.Set("dispositions", []any{dispositionFor(f, "accepted_must_fix", 0)})
			tc.mutate(d)
			_, err := ValidateManagerResult(d, candidates, false)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t error=%v", tc.valid, err)
			}
		})
	}
}

func TestManagerVerificationResolution(t *testing.T) {
	f := fixtureFinding()
	other := fixtureFinding().Copy()
	other.Set("title", "Other finding")
	d := cleanManager()
	d.Set("status", "blocked")
	d.Set("blocker_kind", "verification")
	d.Set("must_fix", []any{f})
	d.Set("verification", []any{"Run local tests"})
	d.Set("dispositions", []any{dispositionFor(f, "accepted_must_fix", 0), dispositionFor(other, "escalated", nil)})
	candidates := append(candidateFor(f), candidateFor(other)...)
	got, err := ValidateManagerResult(d, candidates, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Get("status") != "fix_required" || got.Get("blocker_kind") != nil || !contains(array(got.Get("verification")), VerificationFollowup) {
		t.Fatal("missing trusted verification resolution")
	}
	if d.Get("status") != "blocked" {
		t.Fatal("mutated input")
	}
	if _, err := ValidateManagerResult(got, candidates, false); err == nil {
		t.Fatal("accepted resolved escalation without trusted flag")
	}
	if _, err := ValidateManagerResult(got, candidates, true); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeReviewResult(t *testing.T) {
	a := fixtureFinding()
	a.Set("severity", "medium")
	b := a.Copy()
	b.Set("id", "f2")
	b.Set("severity", "HİGH")
	d := cleanManager()
	d.Set("must_fix", []any{a, b})
	d.Set("verification", []any{"test", "test"})
	got, err := NormalizeReviewResult(pyjson.O(), d)
	if err != nil {
		t.Fatal(err)
	}
	if !pyjson.Equal(got.Get("must_fix"), []any{a}) || !pyjson.Equal(got.Get("verification"), []any{"test"}) || got.Get("status") != "fix_required" {
		t.Fatal("normalization differs")
	}
	for _, key := range []string{"must_fix", "optional", "verification", "status"} {
		copy := d.Copy()
		copy.Delete(key)
		_, err := NormalizeReviewResult(pyjson.O(), copy)
		var typed *Error
		if !errors.As(err, &typed) || typed.Class != "KeyError" {
			t.Fatalf("missing %s: %v", key, err)
		}
	}
	b.Set("severity", 1)
	_, err = NormalizeReviewResult(pyjson.O(), d)
	var typed *Error
	if !errors.As(err, &typed) || typed.Class != "AttributeError" {
		t.Fatalf("severity: %v", err)
	}
}

func TestSpecificationAndOptionalPolicy(t *testing.T) {
	for _, profile := range []string{Standard, Lightweight} {
		p, err := Specification(profile)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = ValidateSpecification(p); err != nil {
			t.Fatal(err)
		}
		p.Set("optional_cap", true)
		if _, err = ValidateSpecification(p); err == nil {
			t.Fatal("accepted bool cap")
		}
	}
	r := pyjson.O("contract", "AC", "verification", "Tests", "diff", "diff", "lenses", []any{"requirements", "correctness", "security", "resilience", "reuse", "concurrency"}, "optional_lenses", pyjson.O("resilience", pyjson.O("criterion", "contract_evidence", "evidence", " concrete "), "reuse", pyjson.O("criterion", "floor_confirmation", "evidence", "concrete"), "concurrency", pyjson.O("criterion", "manager_high_risk", "evidence", "concrete")), "dropped_lenses", pyjson.O())
	if _, err := ValidateRequest(r); err != nil {
		t.Fatal(err)
	}
	floor := pyjson.O("requirements", pyjson.O("must_fix", []any{fixtureFinding()}))
	routing := pyjson.O("concurrency", pyjson.O("launch", true, "reason", "risk"))
	launched, decisions, err := SelectOptionalLenses(r, floor, routing)
	if err != nil {
		t.Fatal(err)
	}
	if !pyjson.Equal(launched, []any{"resilience", "reuse"}) || decisions.Get("concurrency").(*pyjson.Object).Get("reason") != "skipped: post-floor optional cap of 2 reached" {
		t.Fatal("cap decision")
	}
	p, err := PolicyForLens(r, "concurrency")
	if err != nil || p[2] != "medium" {
		t.Fatalf("policy: %v %v", p, err)
	}
}
