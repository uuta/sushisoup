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

func TestValidatePRBodyLayout(t *testing.T) {
	const lead = "Before, maintainers scanned the test output. After, the body leads with the outcome."
	const visual = "| Before | After |\n| --- | --- |\n| ![before](https://assets.example/before.png) | ![after](https://assets.example/after.png?raw=1) |"
	const evidence = "- `go test ./...` — passed"
	const audit = "Supervisor/human verifies these items before merge.\n- Supervisor-owned: verify deployment"
	drawer := func(evidence string) string {
		return verificationOpen + "\n\n" + evidence + "\n\n" + verificationClose
	}
	submission := pyjson.O("commands", []any{"go test ./..."}, "outcomes", []any{"passed"}, "visual", visual)
	input := pyjson.O("submission_evidence", submission, "unverifiable_external", []any{"Supervisor-owned: verify deployment"})
	const literalCommand = "rg -F '</details>' preview.html"
	const reviewerReport = "Executed `go test ./...` (all 86 tests successful)."
	twoChecks := pyjson.O("submission_evidence", pyjson.O("commands", []any{"go test ./...", "go vet ./..."}, "outcomes", []any{"passed", "no diagnostics"}))
	exactLiteral := pyjson.O("submission_evidence", pyjson.O("commands", []any{literalCommand}, "outcomes", []any{"found the closing tag"}))
	formatted := lead + "\n\n" + visual + "\n\n" + drawer(evidence)
	for _, tc := range []struct {
		name, body, want string
		input            *pyjson.Object
	}{
		{"preserve visual and drawer", formatted + "\n\n" + audit, formatted + "\n\n" + audit, input},
		{"move audit out of drawer", lead + "\n\n" + drawer(evidence+"\n\n"+audit), lead + "\n\n" + drawer(evidence) + "\n\n" + audit, input},
		{"synthesize from parallel arrays", lead, lead + "\n\n" + drawer("Command\n\n<pre><code>go test ./...</code></pre>\n\nOutcome\n\n<pre><code>passed</code></pre>") + "\n\n" + audit, input},
		{"wrap existing verification section", lead + "\n\n## Verification\n\n" + evidence, lead + "\n\n" + drawer(evidence) + "\n\n" + audit, input},
		{"verification section without lead", "## Verification\n\n" + evidence, "", input},
		{"synthesize from command objects", lead, lead + "\n\n" + drawer("Command\n\n<pre><code>go vet ./...</code></pre>\n\nOutcome\n\n<pre><code>succeeded</code></pre>"), pyjson.O("submission_evidence",
			pyjson.O("commands", []any{pyjson.O("command", "go vet ./...", "outcome", "succeeded")}))},
		{"synthesize from reviewer report", lead, lead + "\n\n" + drawer("Command\n\n<pre><code>go test ./...</code></pre>\n\nOutcome\n\n<pre><code>PASS</code></pre>\n\n<pre><code>Run CI after opening the PR</code></pre>"), pyjson.O("verification", []any{"go test ./...: PASS", "Run CI after opening the PR"})},
		{"no evidence", lead, lead, pyjson.O("submission_evidence", pyjson.O("visual", visual))},
		{"no executed verification note", lead + "\n\n" + drawer("No local checks were run."), lead + "\n\n" + drawer("No local checks were run."), nil},
		{"empty drawer", lead + "\n\n" + drawer(""), "", nil},
		{"fenced commands", lead + "\n\n" + drawer("```sh\ngo test ./...\n```\n\npassed"), lead + "\n\n" + drawer("```sh\ngo test ./...\n```\n\npassed") + "\n\n" + audit, input},
		{"empty lead", drawer(evidence), "", input},
		{"comment-only lead", "<!-- Hidden lead -->\n\n" + drawer(evidence), "", input},
		{"audit-only lead", audit + "\n\n" + drawer(evidence), "", input},
		{"unclosed drawer", lead + "\n\n" + verificationOpen + "\n\n" + evidence, "", input},
		{"wrong summary", lead + "\n\n" + strings.Replace(drawer(evidence), "Verification evidence", "Tests", 1), "", input},
		{"nested drawer", lead + "\n\n" + drawer(drawer(evidence)), "", input},
		{"drawer in a code fence", lead + "\n\n```md\n" + drawer(evidence) + "\n```", "", input},
		{"drawer in a comment", lead + "\n\n<!--\n" + drawer(evidence) + "\n-->", "", input},
		{"missing outcome", lead + "\n\n" + drawer("- `go test ./...`"), "", input},
		{"missing second command", lead + "\n\n" + drawer(evidence), "", pyjson.O("submission_evidence",
			pyjson.O("commands", []any{"go test ./...", "go vet ./..."}, "outcomes", []any{"passed", "passed"}))},
		{"hidden verification", lead + "\n\n" + drawer("<!-- "+evidence+" -->\n\nChecks complete."), "", input},
		{"pointer only with input", lead + "\n\n" + drawer("See `tmp/review-result.json` for results."), "", input},
		{"pointer only without input", lead + "\n\n" + drawer("- [Check log](tmp/pm-step-executions/output.json)"), "", nil},
		{"pointer outside drawer", lead + "\n\n## Verification\n\nSee `tmp/review-executions/result.json`.", "", input},
		{"pointer alongside concrete evidence", lead + "\n\n" + drawer(evidence+"\n- Log: `tmp/review-result.json`"), lead + "\n\n" + drawer(evidence+"\n- Log: `tmp/review-result.json`") + "\n\n" + audit, input},
		{"swap two distinct outcomes", lead + "\n\n" + drawer("- `go test ./...` — no diagnostics\n- `go vet ./...` — passed"), "", twoChecks},
		{"exact pairs can be reordered", lead + "\n\n" + drawer("- `go vet ./...` — no diagnostics\n"+evidence), lead + "\n\n" + drawer("- `go vet ./...` — no diagnostics\n"+evidence), twoChecks},
		{"changed command includes original as prefix", lead + "\n\n" + drawer("- `go test ./... -run TestSmoke` — passed"), "", input},
		{"changed outcome includes original as suffix", lead + "\n\n" + drawer("- `go test ./...` — 0 tests passed"), "", input},
		{"pointer in tail verification section", lead + "\n\n" + drawer("No local checks were run.") + "\n\n## Verification\n\n[Log](tmp/review-result.json)", "", nil},
		{"pointer in tail without heading", lead + "\n\n" + drawer("No local checks were run.") + "\n\n[Verification log](tmp/review-result.json)", "", nil},
		{"pointer in verification results heading", lead + "\n\n## Verification results\n\n[Log](tmp/review-result.json)", "", nil},
		{"indented fence before supervisor gate", lead + "\n\n" + drawer(evidence) + "\n\n    ```", lead + "\n\n" + drawer(evidence) + "\n\n    ```\n\n" + audit, input},
		{"literal outcome with Markdown and line breaks", lead,
			lead + "\n\n" + drawer("Command\n\n<pre><code>go test ./...</code></pre>\n\nOutcome\n\n<pre><code>passed [log](https://assets.example/log)&#10;![old](https://assets.example/old.png)&#10;# raw &lt;ok&gt;</code></pre>"),
			pyjson.O("submission_evidence", pyjson.O("commands", []any{"go test ./..."}, "outcomes", []any{"passed [log](https://assets.example/log)\n![old](https://assets.example/old.png)\n# raw <ok>"}))},
		{"preserve reviewer prose reporting executed checks", lead,
			lead + "\n\n" + drawer("<pre><code>"+reviewerReport+"</code></pre>"), pyjson.O("verification", []any{reviewerReport})},
		{"literal drawer tag in inline command", lead + "\n\n" + drawer("- `"+literalCommand+"` — found the closing tag"),
			lead + "\n\n" + drawer("- `"+literalCommand+"` — found the closing tag"), exactLiteral},
		{"literal drawer tag in fenced command", lead + "\n\n" + drawer("```sh\n"+literalCommand+"\n```\n\nfound the closing tag"),
			lead + "\n\n" + drawer("```sh\n"+literalCommand+"\n```\n\nfound the closing tag"), exactLiteral},
		{"reference image table alone is not a lead",
			"| Before | After |\n| --- | --- |\n| ![before][b] | ![after][a] |\n\n[b]: https://assets.example/before.png\n[a]: https://assets.example/after.png\n\n" + drawer(evidence), "", input},
		{"residual section in model output", lead + "\n\n" + drawer(evidence+"\n\n"+residualIssueHeading+"\n- #44: defect"), "", input},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := result("open_pr")
			value.Set("title", "Review outcomes first")
			value.Set("body", tc.body)
			got, err := Validate("pr_preparation", value, tc.input)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted invalid body: %q", Text(got, "body"))
				}
				return
			}
			if err != nil || Text(got, "body") != tc.want {
				t.Fatalf("body = %q, error = %v, want %q", Text(got, "body"), err, tc.want)
			}
			again, err := Validate("pr_preparation", got, tc.input)
			if err != nil || Text(again, "body") != tc.want {
				t.Fatalf("normalization changed on revalidation: %q, error = %v", Text(again, "body"), err)
			}
		})
	}
}
