package reviewprotocol

import (
	"github.com/uuta/sushisoup/internal/pyjson"
	"testing"
)

func TestExternalRequirementsUnicodeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"\u0c5cmissing local tests for PR CI", false},
		{"\u0cdcmissing local tests for PR CI", false},
		{"\U000323b0missing local tests for PR CI", false},
		{"PR CI\u0c5c", true},
		{"missing\u0cdc local tests for PR CI", false},
		{"Missing worktree filesystem checks for PR CI", false},
		{"required worktree filesy for PR CI", false},
		{"PR CI missing worktree fileの checks", false},
		{"required worktreeの filesystem checks for PR CI", true},
		{"missing worktree files for PR CI", false},
		{"PR CIの実行時間を確認", false}, {"PR CI確認", false}, {"確認: PR CI", true}, {"日本PR CI results", false}, {"required: PR CIの test results", false}, {"required: PR CI test results", true}, {"日本missing local tests for PR CI", true}, {"émissing local tests for PR CI", true}, {"missing local tests for PR CI", false}, {"missingの local tests for PR CI", true}, {"missing local testsの結果 for PR CI", true}, {"PR CI٣", false}, {"PR CI²", false}, {"PR CI\u0301", true}, {"PR\u00a0CI", false}, {"PR CI\u3000results", true}, {"PR's CI", true}, {"PR’s own CI", true}, {"pull request CI", true}, {"CI timingの確認", true}, {"CI_job durations", false}, {"ſupervisor-owned", true}, {"Supervisor veriﬁes", true}, {"SUPERVISOR CHECKS", true}, {"missing\nlocal tests for PR CI", true}, {"PRのCIが失敗", false},
	} {
		if got := ExternalRequirement(tc.text); got != tc.want {
			t.Errorf("%q: want %t got %t", tc.text, tc.want, got)
		}
		doc := pyjson.O("status", "blocked", "blocker_kind", "verification", "verification", []any{tc.text}, "must_fix", []any{}, "unverifiable_external", []any{})
		normal := NormalizeExternalRequirements(doc)
		wantStatus := "blocked"
		if tc.want {
			wantStatus = "clean"
		}
		if !tc.want && !pyjson.Equal(normal, doc) {
			t.Errorf("local verification changed %q: %v", tc.text, normal)
		}
		if normal.Get("status") != wantStatus {
			t.Errorf("normalized %q: %v", tc.text, normal)
		}
		if (len(normal.Get("verification").([]any)) == 0) != tc.want || (len(normal.Get("unverifiable_external").([]any)) == 1) != tc.want {
			t.Errorf("requirement routing %q", tc.text)
		}
	}
}
func TestSummaryRestatement(t *testing.T) {
	for _, tc := range []struct {
		summary string
		want    bool
	}{{"accepted \u0c5cf1", true}, {"accepted f1\u0cdc", true}, {"accepted \U000323b0sec-1", true}, {"accepted f1", true}, {"accepted xf1", false}, {"accepted 本f1", false}, {"accepted ٣f1", false}, {"accepted f1の", false}, {"accepted -f1", false}, {"accepted f1-", false}, {"accepted f1_", false}, {"accepted f1\u0301", true}, {"accepted (f1)", true}, {"accepted sec-1", true}, {"accepted sec-10", false}} {
		if got := SummaryRestatement(tc.summary, []string{"f1", "sec-1"}); got != tc.want {
			t.Errorf("%q: want %t got %t", tc.summary, tc.want, got)
		}
	}
}

func TestBoundedAlternativeBacktracking(t *testing.T) {
	for _, tc := range []struct {
		text string
		want string
	}{
		{"worktree files", "worktree files"},
		{"worktree filesystem", "worktree"},
		{"worktree fileの", "worktree"},
		{"worktreeの files", ""},
		{"本worktree files; worktree filesystem", "worktree"},
	} {
		matches := bounded([]string{"worktree files", "worktree file", "worktree"}, tc.text)
		got := ""
		if len(matches) > 0 {
			got = tc.text[matches[0][0]:matches[0][1]]
		}
		if got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.text, got, tc.want)
		}
	}
}
