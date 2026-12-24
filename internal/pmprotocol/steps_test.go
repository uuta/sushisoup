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

func TestPRPreparationBody(t *testing.T) {
	const lead = "Before, reviewers scanned raw logs. Now they can read the outcome first."
	const visuals = "\n\n| Before | After |\n| --- | --- |\n| ![old](https://example.test/old.png) | ![new](https://example.test/new.png) |"
	const gate = "Supervisor/human verifies these items before merge.\n- Check production rollout."
	drawer := func(evidence string) string {
		return "<details>\n<summary>Verification evidence</summary>\n\n" + evidence + "\n\n</details>"
	}
	const records = "- `go test ./...` — passed\n- `go vet ./...` — no diagnostics"
	submission := pyjson.O("commands", []any{"go test ./...", "go vet ./..."}, "outcomes", []any{"passed", "no diagnostics"})
	validate := func(body string, evidence *pyjson.Object, review ...any) (string, error) {
		value := result("open_pr")
		value.Set("title", "PR")
		value.Set("body", body)
		v, err := Validate("pr_preparation", value, pyjson.O(
			"submission_evidence", evidence, "verification", review,
			"unverifiable_external", []any{"Check production rollout."},
		))
		return Text(v, "body"), err
	}
	t.Run("preserves visuals and canonical audit section", func(t *testing.T) {
		base := lead + visuals + "\n\n" + drawer(records)
		for _, body := range []string{base, base + "\n\n" + gate} {
			got, err := validate(body, submission)
			if err != nil || got != base+"\n\n"+gate {
				t.Fatalf("body=%q err=%v", got, err)
			}
		}
	})
	t.Run("accepts per-check pair formatting", func(t *testing.T) {
		body := lead + "\n\n" + drawer("- `go test ./...` (passed)\n- go vet ./...: no diagnostics")
		if _, err := validate(body, submission); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("allows outcome prose that describes a local path", func(t *testing.T) {
		body := "Before: Reviewers opened `tmp/review-result.json` to see what passed. After: They see the paired outcomes in the PR."
		if _, err := validate(body+"\n\n"+drawer(records), submission); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("synthesizes literal evidence after the visual table", func(t *testing.T) {
		command := "rg '<details>.*</details>' internal/pmprotocol"
		outcome := "passed\n# Heading\n[link](https://example.test)\n![image](https://example.test/image.png)\n```"
		evidence := pyjson.O("commands", []any{pyjson.O("command", command, "outcome", outcome)})
		got, err := validate(lead+visuals, evidence)
		if err != nil {
			t.Fatal(err)
		}
		for _, literal := range []string{visuals + "\n\n<details>", "Command: " + command + "\nOutcome: " + outcome, "</details>\n\n" + gate} {
			if !strings.Contains(got, literal) {
				t.Fatalf("body=%q missing %q", got, literal)
			}
		}
		layout, err := readPRBody(got)
		if err != nil || evidenceText(layout.drawer) != "\nVerification evidence\nCommand: "+command+"\nOutcome: "+outcome+"\n\n" {
			t.Fatalf("literal drawer did not render: %v, %s", err, got)
		}
	})
	t.Run("retains completed checks from mixed reviewer prose", func(t *testing.T) {
		got, err := validate(lead, nil, "Ran `go test ./...`; all packages passed. Run the live smoke test later.\n`go vet ./...` — passed\nI invoked `go build ./...` and it succeeded.", "CI is pending.")
		if err != nil {
			t.Fatal(err)
		}
		for _, check := range []string{"Ran `go test ./...`; all packages passed.", "`go vet ./...` — passed", "I invoked `go build ./...` and it succeeded."} {
			if !strings.Contains(got, check) {
				t.Fatalf("missing executed check %q from %s", check, got)
			}
		}
		if strings.Contains(got, "later") || strings.Contains(got, "pending") {
			t.Fatalf("pending checks leaked into %s", got)
		}
	})
	t.Run("recognizes literal disclosure tags in a supplied drawer", func(t *testing.T) {
		command := "rg '<details>' checks.md"
		evidence := pyjson.O("commands", []any{command}, "outcomes", []any{"passed"})
		if _, err := validate(lead+"\n\n"+drawer("- `"+command+"` — passed"), evidence); err != nil {
			t.Fatal(err)
		}
	})
	for _, tc := range []struct {
		name, body string
		evidence   *pyjson.Object
	}{
		{"entire body collapsed", drawer(records), submission},
		{"reference and table only", "[label]: https://example.test\n" + visuals + "\n\n" + drawer(records), submission},
		{"unclosed drawer", lead + "\n\n" + strings.TrimSuffix(drawer(records), "</details>"), submission},
		{"unclosed fence after trimming", lead + "\n\n    ```\n\n``` ", submission},
		{"unclosed disclosure in paragraph", lead + "\n    <details>", submission},
		{"hidden supervisor", lead + "\n\n" + drawer(records+"\n\n"+gate), submission},
		{"hidden residual", lead + "\n\n" + drawer(records+"\n\n"+residualHeading+"\n- #5: Fix"), submission},
		{"wrong summary", lead + "\n\n" + strings.Replace(drawer(records), "Verification evidence", "Tests", 1), submission},
		{"wrong invocation", lead + "\n\n" + drawer(strings.Replace(records, "go test ./...", "go test ./... -run Example", 1)), submission},
		{"wrong pairing", lead + "\n\n" + drawer("- `go test ./...` — no diagnostics\n- `go vet ./...` — passed"), submission},
		{"unsubmitted invocation", lead + "\n\n" + drawer(records+"\n- `go test ./... -run Example` — passed"), submission},
		{"conflicting duplicate prose outcome", lead + "\n\n" + drawer(records+"\n- I ran `go test ./...` and it failed."), submission},
		{"conflicting duplicate outcome", lead + "\n\n" + drawer(records+"\n- `go test ./...` — failed"), submission},
		{"mismatched record as only lead", "## Checks\n\n- `go test ./...` — failed", submission},
		{"hidden verification only", "<!--\n" + records + "\n-->", submission},
		{"hidden verification in drawer", lead + "\n\n" + drawer("<!--\n"+records+"\n-->"), submission},
		{"pointer only in drawer", lead + "\n\n" + drawer("See `tmp/review-result.json`."), nil},
		{"pointer only after drawer", lead + "\n\n" + drawer(records) + "\n\n### Test logs\n\n[report](tmp/review-result.json)", submission},
		{"pointer only under other heading", lead + "\n\n### Diagnostics\n\nSee tmp/pm-step-executions/fixture.json", submission},
		{"code plus pointer only", lead + "\n\n" + drawer("```sh\ngo test ./...\n```\n\n[passed](tmp/review-executions/result.json)"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if body, err := validate(tc.body, tc.evidence); err == nil {
				t.Fatalf("accepted %q", body)
			}
		})
	}
}
