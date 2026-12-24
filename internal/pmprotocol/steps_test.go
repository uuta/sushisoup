package pmprotocol

import (
	"strings"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
)

func result(action string) *pyjson.Object {
	return pyjson.O("action", action, "summary", "Fixture", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", nil)
}
func TestValidationPreservesPythonWhitespaceAndTrustedBody(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"HOME", "PATH", "TMPDIR"} {
		t.Setenv(key, root)
	}
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
		t.Setenv(key, "")
	}
	input := pyjson.O("unverifiable_external", []any{"Supervisor-owned: verify deployment"})
	value := result("open_pr")
	value.Set("title", "PR")
	value.Set("body", "Closes #1")
	validated, err := Validate("pr_preparation", value, input)
	if err != nil || !strings.Contains(Text(validated, "body"), "Supervisor/human verifies these items before merge.\n- Supervisor-owned: verify deployment") {
		t.Fatalf("validated=%v error=%v", validated, err)
	}
	if Text(value, "body") != "Closes #1" {
		t.Fatal("validator mutated input")
	}
	for _, key := range []string{"summary", "title", "body"} {
		bad := value.Copy()
		bad.Set(key, "\x1c\x1d\x1e\x1f")
		if _, err := Validate("pr_preparation", bad, input); err == nil {
			t.Fatalf("Python whitespace accepted for %s", key)
		}
	}
	bad := result("human_attention")
	if _, err := Validate("planning", bad, nil); err == nil {
		t.Fatal("missing reason accepted")
	}
	selection := pyjson.O("action", "select_review", "summary", "Inspected scope", "workflow_identifier", "noninteractive", "workflow_version", "v1", "configuration", false, "human_attention_reason", nil)
	if _, err := Validate("review_selection", selection, nil); err == nil {
		t.Fatal("non-object configuration accepted")
	}
	selection.Set("configuration", pyjson.O("profile", "standard/v1"))
	if _, err := Validate("review_selection", selection, pyjson.O("profile_options", []any{"standard/v1"})); err != nil {
		t.Fatal(err)
	}
}
func TestPromptAndTriage(t *testing.T) {
	prompt, err := Prompt("planning", pyjson.O("z", "日本語", "a", pyjson.O("y", 2, "b", 1)))
	if err != nil || !strings.HasSuffix(prompt, "STEP KIND: planning\nINPUT:\n{\"a\": {\"b\": 1, \"y\": 2}, \"z\": \"日本語\"}") {
		t.Fatalf("prompt=%s error=%v", prompt, err)
	}
	if strings.Count(prompt, DefaultContract()) != 1 || strings.Contains(prompt, "{{default_contract}}") {
		t.Fatalf("planning prompt must carry the default contract once: %s", prompt)
	}
	for _, tc := range []struct{ source, kind, reason string }{{"fix_required", "", "Review fix-round budget exhausted. Fixture"}, {"blocked", "product", "Review blocked (blocker_kind=product). Fixture"}} {
		value, err := Triage(pyjson.O("next_step", "blocked", "review_status", "blocked", "review_summary", "Fixture", "source_review_status", tc.source, "blocker_kind", tc.kind))
		if err != nil || Text(value, "human_attention_reason") != tc.reason {
			t.Fatalf("%v %v", value, err)
		}
	}
}
