package pmprotocol

import (
	"strconv"
	"strings"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
)

func result(action string) *pyjson.Object {
	return pyjson.O("action", action, "summary", "Fixture", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", nil)
}

func TestPRPreparationMasksMultilineNamedCredentials(t *testing.T) {
	const command = "tool --token\\\n  \"command-first\ncommand-last\" --dry-run"
	const outcome = "It's run as tool --token part'outcome-first\noutcome-last',outcome-tail --dry-run. Exit 0."
	const safeCommand = "tool --token\\\n  \"[REDACTED]\" --dry-run"
	const safeOutcome = "It's run as tool --token [REDACTED] --dry-run. Exit 0."
	const safeArgv = "tool --token '[REDACTED]' --dry-run"
	for _, tc := range []struct {
		name, command, promptValue string
		evidence                   *pyjson.Object
	}{
		{"string", safeCommand, strconv.Quote(safeCommand),
			pyjson.O("commands", []any{command}, "outcomes", []any{outcome})},
		{"record", safeCommand, strconv.Quote(safeCommand),
			pyjson.O("commands", []any{pyjson.O("command", command, "outcome", outcome)})},
		{"argv", safeArgv, `["tool", "--token", "[REDACTED]", "--dry-run"]`,
			pyjson.O("commands", []any{[]any{"tool", "--token", "command-first\ncommand-last", "--dry-run"}}, "outcomes", []any{outcome})},
		{"outcome map", safeCommand, strconv.Quote(safeCommand),
			pyjson.O("commands", []any{command}, "outcomes", pyjson.O(command, outcome))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := pyjson.O("submission_evidence", tc.evidence)
			prompt, err := Prompt("pr_preparation", input)
			if err != nil {
				t.Fatal(err)
			}
			value := result("open_pr")
			value.Set("title", "Mask multiline credentials")
			value.Set("body", "The fixture completed.")
			validated, err := Validate("pr_preparation", value, input)
			if err != nil {
				t.Fatal(err)
			}
			body := Text(validated, "body")
			for _, secret := range []string{"command-first", "command-last", "outcome-first", "outcome-last", "outcome-tail"} {
				if strings.Contains(prompt, secret) || strings.Contains(body, secret) {
					t.Errorf("literal %s survived publication", secret)
				}
			}
			if !strings.Contains(prompt, tc.promptValue) || !strings.Contains(prompt, strconv.Quote(safeOutcome)) {
				t.Error("PM prompt is missing the masked command or outcome")
			}
			if !strings.Contains(body, "Command: "+tc.command+"\nOutcome: "+safeOutcome+"\n") {
				t.Errorf("verification drawer is missing the masked command or outcome: %q", body)
			}
		})
	}
}

func TestPRPreparationMasksQuotedArgvCredentials(t *testing.T) {
	const nested = `bash -c "deploy --token 'example-secret'"`
	const unrelated = `bash -c "echo '[REDACTED]'"`
	for _, tc := range []struct {
		name, key string
		argv      []any
		grouped   bool
		extra     bool
		want      []string
	}{
		{"quoted password", "command", []any{"bash", "-c", "deploy --password 'example-secret'"}, false, false,
			[]string{"Command: bash -c 'deploy --password '\"'\"'[REDACTED]'\"'\"''\nOutcome: Passed"}},
		{"multiline token", "command", []any{"bash", "-c", "deploy --token 'first line\nsecond line' --env test"}, false, false,
			[]string{"Command: bash -c 'deploy --token '\"'\"'[REDACTED]'\"'\"' --env test'\nOutcome: Passed"}},
		{"following quoted argument", "command", []any{"bash", "-c", "deploy --token 'example-secret' && echo 'done ok'"}, false, false,
			[]string{`Command: bash -c 'deploy --token '"'"'[REDACTED]'"'"' && echo '"'"'done ok'"'"''`, "Outcome: Passed"}},
		{"adjacent quote fragments in another operand", "command", []any{"bash", "-c", `deploy --token 'example-secret' && echo '[REDACTED]'"suffix"`}, false, false,
			[]string{`Command: bash -c 'deploy --token '"'"'[REDACTED]'"'"' && echo '"'"'[REDACTED]'"'"'"suffix"'`, "Outcome: Passed"}},
		{"literal marker in label", "command", []any{"bash", "-c", `deploy --token example-secret --label "'[REDACTED]'"`}, false, false,
			[]string{`Command: bash -c 'deploy --token [REDACTED] --label "'"'"'[REDACTED]'"'"'"'`, "Outcome: Passed"}},
		{"nested unquoted token before another command", "command", []any{"bash", "-c", `bash -c "deploy --token example-secret" && echo "done ok"`}, false, false,
			[]string{`Command: bash -c 'bash -c "deploy --token [REDACTED]" && echo "done ok"'`, "Outcome: Passed"}},
		{"nested shell", "command", []any{"bash", "-c", nested}, false, false,
			[]string{`Command: bash -c 'bash -c "deploy --token '"'"'[REDACTED]'"'"'"'`, "Outcome: Passed"}},
		{"separate password argument", "command", []any{"deploy", "--password", "example-secret"}, false, false,
			[]string{"Command: deploy --password '[REDACTED]'\nOutcome: Passed"}},
		{"unquoted password", "command", []any{"bash", "-c", "deploy --password example-secret"}, false, false,
			[]string{"Command: bash -c 'deploy --password [REDACTED]'\nOutcome: Passed"}},
		{"variable and label", "command", []any{"bash", "-c", `deploy --token "$TOKEN" --label 'x y'`}, false, false,
			[]string{`Command: bash -c 'deploy --token "$TOKEN" --label '"'"'x y'"'"''`, "Outcome: Passed"}},
		{"grouped command", "command", []any{"bash", "-c", nested}, true, false,
			[]string{`bash -c 'bash -c "deploy --token '"'"'[REDACTED]'"'"'"'`, `Recorded outcomes:` + "\n" + `{"checks": "Passed"}`}},
		{"grouped invocation", "invocation", []any{"bash", "-c", nested}, true, false,
			[]string{`{"invocation": ["bash", "-c", "bash -c \"deploy --token '[REDACTED]'\""]}`, `Recorded outcomes:` + "\n" + `{"checks": "Passed"}`}},
		{"grouped double-quoted token", "invocation", []any{"bash", "-c", `bash -c 'deploy --token "example-secret"'`}, true, false,
			[]string{`{"invocation": ["bash", "-c", "bash -c 'deploy --token \"[REDACTED]\"'"]}`, `Recorded outcomes:` + "\n" + `{"checks": "Passed"}`}},
		{"exact-match pattern", "invocation", []any{"bash", "-c", `grep -Fx -- 'deploy --token [REDACTED]' output.txt`}, false, false,
			[]string{`{"invocation": ["bash", "-c", "grep -Fx -- 'deploy --token [REDACTED]' output.txt"]}`, `Command record 1: {"outcome": "Passed"}`}},
		{"safe escaped quotes", "command", []any{"bash", "-c", `bash -c "deploy --token \"example-secret\" --env test"`}, false, false,
			[]string{`Command: bash -c 'bash -c "deploy --token \"[REDACTED]\" --env test"'`, "Outcome: Passed"}},
		{"ambiguous invocation", "invocation", []any{"bash", "-c", nested}, false, true,
			[]string{`{"invocation": ["bash", "-c", "bash -c \"deploy --token '[REDACTED]'\""], "reproduction": "go test ./... -run Repro"}`,
				`Recorded outcomes:` + "\n" + `Command record 1: {"outcome": "Passed"}`}},
		{"cmd", "cmd", []any{"bash", "-c", nested}, false, false,
			[]string{`{"cmd": ["bash", "-c", "bash -c \"deploy --token '[REDACTED]'\""]}`, `Command record 1: {"outcome": "Passed"}`}},
		{"argv", "argv", []any{"bash", "-c", nested}, false, false,
			[]string{`{"argv": ["bash", "-c", "bash -c \"deploy --token '[REDACTED]'\""]}`, `Command record 1: {"outcome": "Passed"}`}},
		{"cmd with nested unquoted token", "cmd", []any{"bash", "-c", `bash -c "deploy --token example-secret"`}, false, false,
			[]string{`{"cmd": ["bash", "-c", "bash -c \"deploy --token [REDACTED]\""]}`, `Command record 1: {"outcome": "Passed"}`}},
		{"argv with nested unquoted token", "argv", []any{"bash", "-c", `bash -c "deploy --token example-secret"`}, false, false,
			[]string{`{"argv": ["bash", "-c", "bash -c \"deploy --token [REDACTED]\""]}`, `Command record 1: {"outcome": "Passed"}`}},
		{"invocation with nested unquoted token", "invocation", []any{"bash", "-c", `bash -c "deploy --token example-secret"`}, false, false,
			[]string{`{"invocation": ["bash", "-c", "bash -c \"deploy --token [REDACTED]\""]}`, `Command record 1: {"outcome": "Passed"}`}},
		{"invocation with nested escaped quotes", "invocation", []any{"bash", "-c", `bash -c "deploy --token \"example-secret\"" && echo "done ok"`}, false, false,
			[]string{`{"invocation": ["bash", "-c", "bash -c \"deploy --token \\\"[REDACTED]\\\"\" && echo \"done ok\""]}`, `Command record 1: {"outcome": "Passed"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := pyjson.O(tc.key, tc.argv)
			if tc.extra {
				record.Set("reproduction", "go test ./... -run Repro")
			}
			submission := pyjson.O("commands", []any{record})
			if tc.grouped {
				submission.Set("commands", []any{record, []any{"bash", "-c", unrelated}})
				submission.Set("outcomes", pyjson.O("checks", "Passed"))
			} else {
				record.Set("outcome", "Passed")
			}
			input := pyjson.O("submission_evidence", submission)
			value := result("open_pr")
			value.Set("title", "Publish masked verification evidence")
			value.Set("body", "Recorded checks appear in the verification drawer.")
			validated, err := Validate("pr_preparation", value, input)
			if err != nil {
				t.Fatal(err)
			}
			body := Text(validated, "body")
			for _, secret := range []string{"example-secret", "first line", "second line"} {
				if strings.Contains(body, secret) {
					t.Errorf("published body contains fixture credential %q", secret)
				}
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want+"\n") {
					t.Errorf("expected %q in body %q", want, body)
				}
			}
			if tc.grouped && !strings.Contains(body, "\n"+`bash -c 'bash -c "echo '"'"'[REDACTED]'"'"'"'`+"\n") {
				t.Errorf("grouped drawer changed the unrelated invocation: %q", body)
			}
			if tc.extra && strings.Contains(body, "\nOutcome: Passed\n") {
				t.Errorf("grouped drawer assigned an ambiguous outcome to a command: %q", body)
			}
		})
	}
}

func TestPRPreparationMasksNonTextCredentialFields(t *testing.T) {
	for _, tc := range []struct{ name, key, literal, secret string }{
		{"number", "api_key", "9461082753", "9461082753"},
		{"list", "token", `["fixture-list-secret", 42]`, "fixture-list-secret"},
		{"object", "password", `{"value": "fixture-object-secret"}`, "fixture-object-secret"},
	} {
		for _, location := range []string{"grouped outcomes", "command record"} {
			t.Run(tc.name+"/"+location, func(t *testing.T) {
				raw, err := pyjson.Decode([]byte(tc.literal))
				if err != nil {
					t.Fatal(err)
				}
				record := pyjson.O("invocation", []any{"go", "test", "./..."})
				submission := pyjson.O("commands", []any{record})
				if location == "command record" {
					record.Set(tc.key, raw)
					record.Set("outcome", "Passed")
				} else {
					submission.Set("outcomes", pyjson.O("checks", "Passed", tc.key, raw))
				}
				value := result("open_pr")
				value.Set("title", "Publish masked verification evidence")
				value.Set("body", "Recorded checks appear in the verification drawer.")
				validated, err := Validate("pr_preparation", value, pyjson.O("submission_evidence", submission))
				if err != nil {
					t.Fatal(err)
				}
				body := Text(validated, "body")
				if !strings.Contains(body, strconv.Quote(tc.key)+`: "[REDACTED]"`) ||
					!strings.Contains(body, `"Passed"`) || strings.Contains(body, tc.secret) {
					t.Fatalf("drawer must preserve the recorded outcome and mask the entire credential field: %q", body)
				}
			})
		}
	}
}

func TestPRPreparationRejectsCredentialInModelDescription(t *testing.T) {
	value := result("open_pr")
	value.Set("title", "Publish masked verification evidence")
	value.Set("body", "Deployment uses TOKEN&#61;fixture-description-secret.")
	input := pyjson.O("submission_evidence", pyjson.O("commands", []any{"go test ./..."}, "outcomes", []any{"Passed"}))
	_, err := Validate("pr_preparation", value, input)
	if err == nil || !strings.Contains(err.Error(), "open_pr body contains a credential in rendered text or a link") {
		t.Fatalf("expected rendered credential rejection, got %v", err)
	}
}

func TestPRPreparationInlineCodeCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		reject     bool
	}{
		{"token argument", "The script passes a quoted `--token` argument as a single value.", false},
		{"password option", "The command has a new `--password` option.", false},
		{"API key flag", "Reads the `--api-key` flag from the caller.", false},
		{"two options", "Adds `--token` and `--password` to the command.", false},
		{"assignment mention", "Checks that `API_KEY=` is set.", false},
		{"list", "- The `--token` option.\n- The `--password` option.", false},
		{"closing parenthesis", "The command accepts one credential (the `--token` option).", false},
		{"closing double quote", "The help text says \"use the `--token` option\".", false},
		{"closing single quote", "The help text says 'use the `--token` option'.", false},
		{"emphasized code", "The command accepts the *`--token`* option.", false},
		{"bold code", "The command accepts the **`--token`** option.", false},
		{"code value", "The command uses `--token` `fixture7`.", true},
		{"plain value", "The command uses `--token` fixture7.", true},
		{"bold value", "The command uses `--token` **fixture7**.", true},
		{"bold option", "The command uses **--token** fixture7.", true},
		{"colon after code", "The command uses `password`: fixture7.", true},
		{"adjacent assignment", "The command uses `API_KEY=`fixture7.", true},
		{"assignment with code value", "The command uses `API_KEY=` `fixture7`.", true},
		{"HTML split option", "The command uses --tok<b></b>en fixture7.", true},
		{"empty code after split option", "The command uses --tok<b></b>en<code></code> fixture.", true},
		{"code covers only end of option", "The command uses --tok`en` fixture.", true},
		{"authorization header", "The request uses `Authorization:` Basic fixture7.", true},
		{"bearer header", "The request uses `Bearer` fixture.", true},
		{"PEM header", "The fixture uses `-----BEGIN` PRIVATE KEY-----fixture7-----END PRIVATE KEY-----.", true},
		{"nonbreaking space in value", "The command uses `--password` fixture.&nbsp;7.", true},
		{"semicolon in password", "The fixture sets `password:` fixture;7.", true},
		{"quoted fragment in password", "The fixture sets `password:` fixture\" suffix7\".", true},
		{"digits in adjacent formatting", "The command uses `--password` fixture<b>7</b>.", true},
		{"letters in code value", "The command uses `--token` `fixture`.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := result("open_pr")
			value.Set("title", "Document command options")
			value.Set("body", tc.body)
			validated, err := Validate("pr_preparation", value, pyjson.O())
			if tc.reject {
				if err == nil || !strings.Contains(err.Error(), "open_pr body contains a credential in rendered text or a link") {
					t.Fatalf("expected rendered credential rejection, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := Text(validated, "body"); got != tc.body {
				t.Errorf("published body = %q, want %q", got, tc.body)
			}
		})
	}
}

func TestPRPreparationRejectsCredentialInModelDrawer(t *testing.T) {
	value := result("open_pr")
	value.Set("title", "Publish masked verification evidence")
	value.Set("body", "Recorded checks appear below.\n\n<details>\n<summary>Verification evidence</summary>\n\nDeployment uses TOKEN&#61;fixture-drawer-secret.\n\n</details>")
	input := pyjson.O("submission_evidence", pyjson.O("commands", []any{"go test ./..."}, "outcomes", []any{"Passed"}))
	_, err := Validate("pr_preparation", value, input)
	if err == nil || !strings.Contains(err.Error(), "open_pr body contains a credential in rendered text or a link") {
		t.Fatalf("expected rendered credential rejection, got %v", err)
	}
}

func TestPRPreparationMasksCurlEvidence(t *testing.T) {
	const outcome = `Smoke check passed after "curl -u bob:outcome-fixture https://x.dev/a"`
	const safeOutcome = `Smoke check passed after "curl -u bob:[REDACTED] https://x.dev/a"`
	const safeReview = "I ran: `curl --user=bob:[REDACTED] https://x.dev/a` and it passed."
	review := strings.Replace(safeReview, "[REDACTED]", "review-fixture", 1)
	for _, tc := range []struct {
		name      string
		command   any
		published string
	}{
		{"string", "curl --user bob:command-fixture", "curl --user bob:[REDACTED]"},
		{"record", pyjson.O("command", "curl -u 'bob:command-fixture with spaces'", "outcome", outcome),
			"curl -u 'bob:[REDACTED]'"},
		{"single-quoted literal dollar", "curl -u 'bob:$API_PASS'", "curl -u 'bob:[REDACTED]'"},
		{"argv", []any{"curl", "-u", "bob:command-fixture 'with spaces'"},
			"curl -u 'bob:[REDACTED]'"},
		{"argv record", pyjson.O("command", []any{"curl", "--user=bob:$API_PASS"}, "outcome", outcome),
			"curl '--user=bob:[REDACTED]'"},
		{"container named curl", "docker run --name curl -u 1000:1000 img", "docker run --name curl -u 1000:[REDACTED] img"},
		{"filename named curl", "sort curl -u a:b", "sort curl -u a:[REDACTED]"},
		{"conditional command", "if curl -u bob:command-fixture https://x.dev; then echo ok; fi",
			"if curl -u bob:[REDACTED] https://x.dev; then echo ok; fi"},
		{"wrapped argv", []any{"docker", "exec", "app", "curl", "-u", "bob:command-fixture"},
			"docker exec app curl -u 'bob:[REDACTED]'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := pyjson.O("commands", []any{tc.command})
			if _, inline := tc.command.(*pyjson.Object); !inline {
				evidence.Set("outcomes", []any{outcome})
			}
			input := pyjson.O("submission_evidence", evidence, "verification", []any{review},
				"review_summary", "The check exposed a password after curl -u bob:summary-fixture https://x.dev/a",
				"must_fix", []any{pyjson.O("evidence", "I ran: curl -u bob:finding-fixture https://x.dev/a")})
			for _, step := range []string{"pr_preparation", "fix_handoff"} {
				prompt, err := Prompt(step, input)
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{"command-fixture", "outcome-fixture", "review-fixture", "$API_PASS", "summary-fixture", "finding-fixture"} {
					if strings.Contains(prompt, secret) {
						t.Errorf("literal %s password survived in %s prompt", secret, step)
					}
				}
				for _, want := range []string{
					`Smoke check passed after \"curl -u bob:[REDACTED] https://x.dev/a\"`,
					safeReview,
					"The check exposed a password after curl -u bob:[REDACTED] https://x.dev/a",
					"I ran: curl -u bob:[REDACTED] https://x.dev/a",
				} {
					if !strings.Contains(prompt, want) {
						t.Errorf("%s prompt missing %q", step, want)
					}
				}
			}
			const lead = "Verification evidence now protects Basic Auth passwords."
			drawer := "<details>\n<summary>Verification evidence</summary>\n\n"
			value := result("open_pr")
			value.Set("title", "Protect curl credentials")
			value.Set("body", lead+"\n\n"+drawer+"- `"+tc.published+"` — passed.\n\n</details>")
			validated, err := Validate("pr_preparation", value, input)
			if err != nil {
				t.Fatal(err)
			}
			body := Text(validated, "body")
			for _, secret := range []string{"command-fixture", "outcome-fixture", "review-fixture", "$API_PASS"} {
				if strings.Contains(body, secret) {
					t.Errorf("literal %s password survived in the PR body", secret)
				}
			}
			for _, want := range []string{drawer, "Command: " + tc.published + "\nOutcome: " + safeOutcome, safeReview} {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %q:\n%s", want, body)
				}
			}
		})
	}
}

func TestPRPreparationPreservesCurlEvidenceBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, source, published, forbidden string
		outcome                            bool
	}{
		{"prose from curl",
			"Smoke check succeeded with status 0 from curl -u bob:outcome-fixture https://x.dev/a",
			"Smoke check succeeded with status 0 from curl -u bob:[REDACTED] https://x.dev/a", "outcome-fixture", true},
		{"sort operands without curl", "sort with -u a:b", "sort with -u a:b", "a:[REDACTED]", false},
		{"sort operands after curl", "sort with curl -u a:b", "sort with curl -u a:[REDACTED]", "a:b", false},
		{"escaped argument quotes",
			`Passed after "curl -u \"bob:first-fixture second-fixture\" https://x.dev/a"`,
			`Passed after "curl -u \"bob:[REDACTED]\" https://x.dev/a"`, "second-fixture", true},
		{"quoted outcome after ordinary wording",
			`The command was "curl -u bob:outcome-fixture https://x.dev/a". Exit 0.`,
			`The command was "curl -u bob:[REDACTED] https://x.dev/a". Exit 0.`, "outcome-fixture", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command, outcome := tc.source, "exit 0"
			line := "Command: " + tc.published
			if tc.outcome {
				command, outcome = "fixture-check --local", tc.source
				line = "Outcome: " + tc.published
			}
			input := pyjson.O("submission_evidence", pyjson.O("commands", []any{command}, "outcomes", []any{outcome}))
			prompt, err := Prompt("pr_preparation", input)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(prompt, strconv.Quote(tc.published)) || strings.Contains(prompt, tc.forbidden) {
				t.Fatal("prompt did not preserve the expected evidence")
			}
			value := result("open_pr")
			value.Set("title", "Fixture")
			value.Set("body", "The fixture completed.")
			validated, err := Validate("pr_preparation", value, input)
			if err != nil {
				t.Fatal(err)
			}
			body := Text(validated, "body")
			if !strings.Contains(body, line+"\n") || strings.Contains(body, tc.forbidden) {
				t.Fatalf("drawer did not preserve the expected evidence: %q", body)
			}
		})
	}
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
	const before = "![old](https://example.test/old.png?key=desktop)"
	const after = "![new](https://example.test/new.png?key=mobile)"
	const visuals = "\n\n| Before | After |\n| --- | --- |\n| " + before + " | " + after + " |"
	const gate = "Supervisor/human verifies these items before merge.\n- Check production rollout."
	drawer := func(evidence string) string {
		return "<details>\n<summary>Verification evidence</summary>\n\n" + evidence + "\n\n</details>"
	}
	const records = "- `go test ./...` — passed\n- `go vet ./...` — no diagnostics"
	canonicalDrawer := drawer("```\nCommand: go test ./...\nOutcome: passed\n```\n\n" +
		"```\nCommand: go vet ./...\nOutcome: no diagnostics\n```")
	submission := pyjson.O("commands", []any{"go test ./...", "go vet ./..."}, "outcomes", []any{"passed", "no diagnostics"},
		"before", before, "after", after)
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
		prompt, err := Prompt("pr_preparation", pyjson.O("submission_evidence", submission))
		if err != nil || !strings.Contains(prompt, before) || !strings.Contains(prompt, after) {
			t.Fatalf("submitted visual links changed in the prompt: %v", err)
		}
		base := lead + visuals + "\n\n" + drawer(records)
		want := lead + visuals + "\n\n" + canonicalDrawer + "\n\n" + gate
		for _, body := range []string{base, base + "\n\n" + gate, want} {
			got, err := validate(body, submission)
			if err != nil || got != want {
				t.Fatalf("body=%q err=%v", got, err)
			}
		}
	})
	t.Run("repairs model formatting from authoritative evidence", func(t *testing.T) {
		const behavior = "Go tests now fail fast when a fixture is missing, so maintainers see the cause immediately."
		for _, tc := range []struct{ name, lead, tail string }{
			{"paraphrased outcome", lead, drawer("- `go test ./...` — PASS.\n- `go vet ./...` — found no diagnostics")},
			{"Supervisor heading after drawer", lead, drawer(records) + "\n\n### Supervisor/human verifies these items before merge.\n\n- Check production rollout."},
			{"Supervisor heading without drawer", lead, "**Supervisor/human verifies these items before merge:**\n\n- Check production rollout."},
			{"bare lead", lead, ""},
			{"behavioral lead", behavior, drawer(records)},
			{"behavioral lead names the command", "go test ./... failed without an actionable diagnostic before. It now identifies the missing fixture.", drawer(records)},
			{"different invocation", lead, drawer(strings.Replace(records, "go test ./...", "go test ./... -run Example", 1))},
			{"swapped outcomes", lead, drawer("- `go test ./...` — no diagnostics\n- `go vet ./...` — passed")},
			{"unsubmitted invocation", lead, drawer(records + "\n- `go test ./... -run Example` — passed")},
			{"conflicting prose", lead, drawer(records + "\n- I ran `go test ./...` and it failed.")},
			{"conflicting duplicate", lead, drawer(records + "\n- `go test ./...` — failed")},
			{"conflicting quote", lead, drawer(records + "\n\n> `go test ./...` — failed")},
			{"conflicting nested text", lead, drawer(records + "\n\n<div>go test ./... failed.</div>")},
			{"hidden model evidence", lead, drawer("<!--\n" + records + "\n-->")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := validate(tc.lead+visuals+"\n\n"+tc.tail, submission)
				want := tc.lead + visuals + "\n\n" + canonicalDrawer + "\n\n" + gate
				if err != nil || got != want {
					t.Fatalf("body=%q err=%v", got, err)
				}
			})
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
		layout, err := readPRBody(got, true)
		if err != nil || evidenceText(layout.drawer) != "\nVerification evidence\nCommand: "+command+"\nOutcome: "+outcome+"\n\n" {
			t.Fatalf("literal drawer did not render: %v, %s", err, got)
		}
	})
	t.Run("recovers recorded pairs despite extra metadata", func(t *testing.T) {
		const command = "go test ./..."
		const outcome = "passed"
		records := []any{pyjson.O("command", command, "outcome", outcome)}
		for _, tc := range []struct {
			name     string
			commands []any
			outcomes any
		}{
			{"inline result with scalar summary", records, "pass"},
			{"inline result with conflicting secondary metadata", records, []any{"failed"}},
			{"parallel pair with extra result", []any{command}, []any{outcome, "unpaired result"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				evidence := pyjson.O("commands", tc.commands, "outcomes", tc.outcomes)
				got, err := validate(lead, evidence)
				want := lead + "\n\n" + drawer("```\nCommand: "+command+"\nOutcome: "+outcome+"\n```") + "\n\n" + gate
				if err != nil || got != want {
					t.Fatalf("body=%q err=%v", got, err)
				}
			})
		}
	})
	t.Run("recovers exact pairs from stored outcome formats", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			evidence string
			records  string
		}{
			{"inline result", `{"commands":[{"command":"go test ./...","result":"passed"}]}`, "Command: go test ./...\nOutcome: passed"},
			{"numeric exit code", `{"commands":[{"command":"go test ./...","exit_code":0,"log":"tmp/test.log"}]}`, "Command: go test ./...\nOutcome: exit 0"},
			{"nonzero exit", `{"commands":[{"command":"go test ./...","exit":1}]}`, "Command: go test ./...\nOutcome: exit 1"},
			{"argv with shell quoting", `{"commands":[{"command":["go","vet","./pkg with spaces"],"exit_code":0}]}`, "Command: go vet './pkg with spaces'\nOutcome: exit 0"},
			{"argv masks credential before quoting", `{"commands":[{"command":["example","--token","fixture-secret 'other-secret"],"exit_code":0}]}`, "Command: example --token '[REDACTED]'\nOutcome: exit 0"},
			{"measured outcome after path", `{"commands":["go test -bench ."],"outcomes":["Median over five runs on tmp/bench.log: 12.195 µs"]}`, "Command: go test -bench .\nOutcome: Median over five runs on tmp/bench.log: 12.195 µs"},
			{"worktree state with path", `{"commands":["git status --short"],"outcomes":["Clean worktree after commit; evidence remains ignored under tmp/502"]}`, "Command: git status --short\nOutcome: Clean worktree after commit; evidence remains ignored under tmp/502"},
			{"descriptive result without a status word", `{"commands":["docker rm fixture"],"outcomes":["Removed the final disposable container."]}`, "Command: docker rm fixture\nOutcome: Removed the final disposable container."},
			{"outcome keys", `{"commands":["go test ./..."],"outcomes":{"go test ./...":"passed","go test ./... -race":"failed"}}`, "Command: go test ./...\nOutcome: passed"},
			{"outcome records in reverse order", `{"commands":["go test ./...","go vet ./..."],"outcomes":[{"command":"go vet ./...","outcome":"no diagnostics"},{"command":"go test ./...","outcome":"passed"}]}`,
				"Command: go test ./...\nOutcome: passed\n```\n\n```\nCommand: go vet ./...\nOutcome: no diagnostics"},
			{"credential in command key", `{"commands":["TOKEN=fixture-secret go test ./..."],"outcomes":{"TOKEN=fixture-secret go test ./...":"passed","TOKEN=other-secret go test ./...":"failed"}}`, "Command: TOKEN=[REDACTED] go test ./...\nOutcome: passed"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				value, err := pyjson.Decode([]byte(tc.evidence))
				if err != nil {
					t.Fatal(err)
				}
				got, err := validate(lead, Object(value))
				want := lead + "\n\n" + drawer("```\n"+tc.records+"\n```") + "\n\n" + gate
				if err != nil || got != want || strings.Contains(got, "fixture-secret") || strings.Contains(got, "other-secret") {
					t.Fatalf("body=%q err=%v", got, err)
				}
				prompt, err := Prompt("pr_preparation", pyjson.O("submission_evidence", value))
				if err != nil || strings.Contains(prompt, "fixture-secret") || strings.Contains(prompt, "other-secret") {
					t.Fatal("prompt retained an unredacted credential or failed to render", err)
				}
			})
		}
	})
	t.Run("renders grouped outcomes without guessing pairs", func(t *testing.T) {
		for _, tc := range []struct{ name, evidence, commands, outcomes string }{
			{"shorter outcomes list", `{"commands":["go test ./...","go vet ./..."],"outcomes":["passed"]}`,
				"go test ./...\ngo vet ./...", `["passed"]`},
			{"topic outcomes and keys", `{"commands":["go build ./...","go test ./...","go vet ./..."],"outcomes":{"build_and_vet":"All three commands exited 0.","lint":"Passed."}}`,
				"go build ./...\ngo test ./...\ngo vet ./...", `{"build_and_vet": "All three commands exited 0.", "lint": "Passed."}`},
			{"nested and numeric outcomes", `{"commands":["go test ./..."],"outcomes":{"unit":"pass","live_run":{"listed":2845,"parsed":3},"zero_exit":1}}`,
				"go test ./...", `{"unit": "pass", "live_run": {"listed": 2845, "parsed": 3}, "zero_exit": 1}`},
			{"alternate command key", `{"commands":[{"cmd":"dart format lib test","outcome":"clean after format"}]}`,
				`{"cmd": "dart format lib test"}`, `Command record 1: {"outcome": "clean after format"}`},
			{"unfamiliar command key", `{"commands":[{"script":"check-fixtures","exit_code":0}]}`,
				`{"script": "check-fixtures"}`, `Command record 1: {"exit_code": 0}`},
			{"partially reported commands", `{"commands":[{"command":"go test ./...","result":"passed"},{"command":"go vet ./..."}]}`,
				"go test ./...\ngo vet ./...", `Command record 1: {"result": "passed"}`},
			{"named result for a different invocation", `{"commands":["go test ./..."],"outcomes":[{"command":"go test ./... -race","outcome":"passed"}]}`,
				"go test ./...", `[{"command": "go test ./... -race", "outcome": "passed"}]`},
			{"conflicting named records stay literal", `{"commands":["go test ./..."],"outcomes":[{"command":"go test ./...","outcome":"passed"},{"command":"go test ./...","outcome":"failed"}]}`,
				"go test ./...", `[{"command": "go test ./...", "outcome": "passed"}, {"command": "go test ./...", "outcome": "failed"}]`},
			{"pointer alongside independently recorded result", `{"commands":[{"command":"go test ./...","outcome":"tmp/review-result.json"}],"outcomes":["passed"]}`,
				"go test ./...", `Command record 1: {"outcome": "tmp/review-result.json"}` + "\n" + `["passed"]`},
			{"nested credentials and markup", `{"commands":[{"cmd":["probe","--token","fixture-secret 'other-secret"]}],"outcomes":{"observed":{"api_key":"fixture-secret","payload":"redacted output TOKEN=fixture-secret","literal":"</details>"}}}`,
				`{"cmd": ["probe", "--token", "[REDACTED]"]}`, `{"observed": {"api_key": "[REDACTED]", "payload": "redacted output TOKEN=[REDACTED]", "literal": "</details>"}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				value, err := pyjson.Decode([]byte(tc.evidence))
				if err != nil {
					t.Fatal(err)
				}
				got, err := validate(lead, Object(value))
				want := lead + "\n\n" + drawer("```\nCommands:\n"+tc.commands+"\n\nRecorded outcomes:\n"+tc.outcomes+"\n```") + "\n\n" + gate
				if err != nil || got != want {
					t.Fatalf("body=%q err=%v", got, err)
				}
			})
		}
	})
	t.Run("renders Supervisor placeholders as text outside the drawer", func(t *testing.T) {
		criterion := "Deploy <package> from <https://example.test> and check `claim:<generation>:retry`."
		value := result("open_pr")
		value.Set("title", "PR")
		value.Set("body", lead)
		input := pyjson.O("submission_evidence", submission, "unverifiable_external", []any{criterion})
		got, err := Validate("pr_preparation", value, input)
		want := lead + "\n\n" + canonicalDrawer + "\n\n" + supervisorHeading + "\n- " + strings.Replace(criterion, "<package>", "&lt;package>", 1)
		if err != nil || Text(got, "body") != want {
			t.Fatalf("body=%q err=%v", Text(got, "body"), err)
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
	t.Run("retains plain reviewer results", func(t *testing.T) {
		for _, check := range []string{"go test ./... passed.", "I ran `go test ./...` and it was green."} {
			got, err := validate(lead, nil, check)
			if err != nil || !strings.Contains(got, drawer("```\n"+check+"\n```")) {
				t.Fatalf("reviewer check=%q body=%q err=%v", check, got, err)
			}
		}
	})
	t.Run("validates complete outcomes in reviewer prose with log references", func(t *testing.T) {
		for _, tc := range []struct {
			record string
			kept   bool
		}{
			{"go test ./... — whether it passed is in tmp/a.log", false},
			{"go test ./... whether it passed is in tmp/a.log", false},
			{"`go test ./...` — whether it passed is in tmp/a.log", false},
			{"rg 'whether it passed in CI' docs — exit 0; full log in tmp/a.log", true},
			{"go test ./... passed — full log in tmp/a.log", true},
			{"go test ./... passed — failure details in tmp/a.log", true},
			{"go test ./... passed — pass/fail counts in tmp/a.log", true},
			{"rg 'passed' docs — failure details in tmp/a.log", false},
			{`rg "a \"passed\" example" docs — pass/fail counts in tmp/a.log`, false},
			{"rg '結果 passed' docs — passed; full log in tmp/a.log", true},
			{"rg '結果 passed' docs passed — failure details in tmp/a.log", true},
		} {
			t.Run(tc.record, func(t *testing.T) {
				got, err := validate(lead, nil, tc.record)
				want := lead
				if tc.kept {
					want += "\n\n" + drawer("```\n"+tc.record+"\n```")
				}
				want += "\n\n" + gate
				if err != nil || got != want {
					t.Fatalf("body=%q want %q, err=%v", got, want, err)
				}
			})
		}
	})
	t.Run("accepts concise Before and After bullets", func(t *testing.T) {
		body := "- Before, maintainers opened raw logs → After, failed checks appear beside their commands."
		if _, err := validate(body+"\n\n"+drawer(records), submission); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("uses publication-safe evidence in prompt and drawer", func(t *testing.T) {
		const command = `CHECK_TOKEN="fixture test credential" go test ./...`
		const outcome = "passed; inspected postgres://fixture:fixture-dsn-secret@localhost/db"
		const safeCommand = `CHECK_TOKEN="[REDACTED]" go test ./...`
		const safeOutcome = "passed; inspected postgres://[REDACTED]@localhost/db"
		evidence := pyjson.O("commands", []any{command}, "outcomes", []any{outcome})
		prompt, err := Prompt("pr_preparation", pyjson.O("submission_evidence", evidence))
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{
			lead,
			lead + "\n\n" + drawer("```\nCommand: "+command+"\nOutcome: "+outcome+"\n```"),
			lead + "\n\n" + drawer("```\nCommand: "+safeCommand+"\nOutcome: "+safeOutcome+"\n```"),
		} {
			got, err := validate(body, evidence)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"fixture test credential", "fixture-dsn-secret"} {
				if strings.Contains(got, secret) || strings.Contains(prompt, secret) {
					t.Fatal("literal credential survived redaction")
				}
			}
			for _, check := range []string{safeCommand, safeOutcome} {
				if !strings.Contains(got, check) {
					t.Fatalf("missing masked evidence %q", check)
				}
			}
		}
		if evidence.Get("commands").([]any)[0] != command || evidence.Get("outcomes").([]any)[0] != outcome {
			t.Fatal("publication redaction changed the original evidence")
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
		{"self-closing disclosure", lead + "\n\n<details/>", nil},
		{"mismatched disclosure closing tag", lead + "\n\n" + strings.Replace(drawer(records), "</details>", "</div>", 1), submission},
		{"unclosed drawer", lead + "\n\n" + strings.TrimSuffix(drawer(records), "</details>"), submission},
		{"unclosed fence after trimming", lead + "\n\n    ```\n\n``` ", submission},
		{"unclosed disclosure in paragraph", lead + "\n    <details>", submission},
		{"hidden supervisor", lead + "\n\n" + drawer(records+"\n\n"+gate), submission},
		{"hidden residual", lead + "\n\n" + drawer(records+"\n\n"+residualHeading+"\n- #5: Fix"), submission},
		{"wrong summary", lead + "\n\n" + strings.Replace(drawer(records), "Verification evidence", "Tests", 1), submission},
		{"mismatched record as only lead", "## Checks\n\n- `go test ./...` — failed", submission},
		{"bare mismatched record as only lead", "go test ./... failed.", submission},
		{"hidden verification only", "<!--\n" + records + "\n-->", submission},
		{"pointer only in drawer", lead + "\n\n" + drawer("See `tmp/review-result.json`."), nil},
		{"pointer only after drawer", lead + "\n\n" + drawer(records) + "\n\n### Test logs\n\n[report](tmp/review-result.json)", submission},
		{"pointer only under other heading", lead + "\n\n### Diagnostics\n\nSee tmp/pm-step-executions/fixture.json", submission},
		{"claim with command in local log", lead + "\n\n" + drawer("I ran the checks and they passed. See tmp/review-result.json for the command."), nil},
		{"batch outcome without a result", lead, pyjson.O("commands", []any{"go test ./...", "go vet ./..."}, "outcomes", pyjson.O("checks", "All commands: see tmp/result.log."))},
		{"batch outcome is a future task", lead, pyjson.O("commands", []any{"go test ./...", "go vet ./..."}, "outcomes", pyjson.O("checks", "All commands should pass."))},
		{"missing submitted outcome", lead, pyjson.O("commands", []any{"go test ./..."})},
		{"submitted outcome points to a report", lead, pyjson.O("commands", []any{"go test ./..."}, "outcomes", []any{"For the full result, see tmp/review-result.json."})},
		{"nested outcomes only point to logs", lead, pyjson.O("commands", []any{"go test ./..."}, "outcomes", pyjson.O("test", pyjson.O("detail", []any{"See tmp/test.log."})))},
		{"worktree outcome only names a report", lead, pyjson.O("commands", []any{"git status --short"}, "outcomes", []any{"For clean worktree status see tmp/status.log."})},
		{"code plus pointer only", lead + "\n\n" + drawer("```sh\ngo test ./...\n```\n\n[passed](tmp/review-executions/result.json)"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if body, err := validate(tc.body, tc.evidence); err == nil {
				t.Fatalf("accepted %q", body)
			}
		})
	}
}

func TestPlanningSynthesisProofMatrix(t *testing.T) {
	proofRow := func(surface, proof string) *pyjson.Object {
		return pyjson.O("surface", surface, "required_behavioral_proof", proof, "regression_anchor", "Compare base and worktree")
	}
	validate := func(t *testing.T, valid bool, rows ...any) {
		t.Helper()
		raw, err := pyjson.Encode(rows, pyjson.Unicode)
		if err != nil {
			t.Fatal(err)
		}
		v := result("handoff_engineer")
		v.Set("instructions", "Implement the narrow change.\n\nProof Matrix:\n```json\n"+string(raw)+"\n```")
		if _, err := Validate(PlanningSynthesis, v, nil); (err == nil) != valid {
			t.Fatalf("valid=%v, got %v", valid, err)
		}
	}
	for _, tc := range []struct {
		name, proof string
		valid       bool
	}{
		{"root route", "http GET / => status is 200", true},
		{"root route status", "http GET / => 200", true},
		{"runtime test", "go test ./internal/store -run TestChallenger => completing with missing usage rolls back", true},
		{"tree changes", "Run `git diff --check` and `git diff --name-status <base> <candidate>` => both exit 0 and the only reported path is canary.txt with status A", true},
		{"tree summary", "rtk git -C /worktree diff --stat base candidate => one file is added", true},
		{"raw tree proof", "Run `git diff --raw --no-abbrev <base> HEAD` => exactly one entry reports status A and a mode change from 000000 to 100755 for canary-external.sh", true},
		{"raw tree proof with patch", "Run `git diff --raw --no-abbrev <base> HEAD -p` => exactly one entry reports status A and a mode change from 000000 to 100755 for canary-external.sh", false},
		{"summary", "git diff --summary base HEAD => one executable file created", true},
		{"name only", "git diff --name-only base HEAD => only canary-external.sh is listed", true},
		{"numeric stat", "git diff --numstat base HEAD => one line added", true},
		{"short stat", "git diff --shortstat base HEAD => one file changed", true},
		{"quoted tree flag with comma", "git diff '--raw', base HEAD => one file changed", true},
		{"tree flag with semicolon", "git diff base HEAD --raw; => one file changed", true},
		{"quoted patch flag with parenthesis", "git diff --raw base HEAD \"--patch\") => one file changed", false},
		{"patch flag with semicolon", "git diff --raw base HEAD --patch; => one file changed", false},
		{"standalone semicolon ends scan", "git diff --raw base HEAD ; --patch => one file changed", true},
		{"option-like path after separator", "git diff --raw base HEAD -- -p => one file changed", true},
		{"tree exit status", "git diff --exit-code base candidate => exit status 1 when the tracked file changes", true},
		{"review replay", "Apply a follow-up review against a real multi-hunk Git diff with overlapping line ranges, then replay the result => one event records the reviewed head", true},
		{"run evidence", "Read store and CLI run evidence for an issue with a competed generation => planning_events contains only the competition event", true},
		{"coverage output", "Read code coverage from the integration test report => the retry branch was exercised", true},
		{"git source search", "git grep -n challenger_policy -- internal/store/launcher.go => a matching line is printed", false},
		{"git worktree source search", "git -C '/path with spaces' grep -n challenger_policy -- internal/store/launcher.go => a matching line is printed", false},
		{"wrapped git source search", "rtk git grep -n challenger_policy -- internal/store/launcher.go => a matching line is printed", false},
		{"wrapped git worktree source search", "rtk git -C /worktree -c color.ui=false grep -n pattern -- file => a matching line is printed", false},
		{"git runtime behavior", "git -C /worktree status --short -- grep => no untracked paths are reported", true},
		{"source only", "rg 'challenger_policy' internal/store/launcher.go => finds the expected field", false},
		{"grep source", "grep challenger_policy internal/store/launcher.go => a matching line is printed", false},
		{"print source", "cat internal/store/launcher.go => prints the matching line", false},
		{"print source range", "sed -n '20,40p' internal/store/launcher.go => prints the matching line", false},
		{"git show source", "rtk git -C /worktree show HEAD:internal/store/launcher.go => prints the matching line", false},
		{"git diff source", "Run `rtk git -C /worktree diff base candidate` => output contains the new field", false},
		{"git diff with patch and summary", "git diff --stat --patch base candidate => output contains the new field", false},
		{"git diff source with exit option", "git diff --exit-code base candidate => output contains the new field", false},
		{"git diff with option-like path", "git diff base candidate -- --stat => output contains the new field", false},
		{"named source test", "go test ./internal/store -run TestChallenger => assert only that the source file contains the field", false},
		{"named test that checks a source file", "go test -run TestChallenger => assert launcher.go contains the field", false},
		{"read source file", "Read `internal/store/launcher.go` => it contains the field", false},
		{"source inspection as behavior", "behavioral_test => inspect source text", false},
		{"missing assertion", "go test ./internal/store -run TestChallenger", false},
		{"empty assertion", "go test ./internal/store -run TestChallenger => ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validate(t, tc.valid, proofRow("planning", tc.proof))
		})
	}
	for _, patch := range []string{"-p", "-u", "--patch", "--patch-with-stat", "--patch-with-raw"} {
		t.Run(patch+" before tree flag", func(t *testing.T) {
			validate(t, false, proofRow("planning", "git diff "+patch+" --raw base HEAD => one file changed"))
		})
		t.Run(patch+" after tree flag", func(t *testing.T) {
			validate(t, false, proofRow("planning", "git diff --raw base HEAD "+patch+" => one file changed"))
		})
	}
	behavior := proofRow("planning", "Read CLI run evidence => planning_events contains one competition event")
	supplement := "git grep -n challenger_policy -- internal/store/launcher.go => a matching line is printed"
	t.Run("supplemental inspection", func(t *testing.T) {
		validate(t, true, proofRow("planning", supplement), behavior)
		validate(t, true, behavior, proofRow("planning", supplement))
	})
	t.Run("unproven surface", func(t *testing.T) {
		validate(t, false, behavior, proofRow("selection", supplement))
	})
	t.Run("malformed supplemental row", func(t *testing.T) {
		validate(t, false, behavior, pyjson.O("surface", "planning", "required_behavioral_proof", supplement))
		validate(t, false, behavior, proofRow("planning", "git grep pattern"))
		validate(t, false, behavior, proofRow("planning", "git grep pattern => "))
	})
	for _, instructions := range []any{nil, "Proof Matrix:", "Proof Matrix:\n```json\n[]\n```"} {
		v := result("handoff_engineer")
		v.Set("instructions", instructions)
		if _, err := Validate(PlanningSynthesis, v, nil); err == nil {
			t.Fatalf("accepted incomplete proof: %v", instructions)
		}
	}
	attention := result("human_attention")
	attention.Set("human_attention_reason", "Owner must select the policy for existing customers.")
	if _, err := Validate(PlanningSynthesis, attention, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPlanningProofMatrixDiagnostics(t *testing.T) {
	const sentinel = "model-answer-sentinel"
	const fence = "Proof Matrix:\n```json\n"
	const endFence = "\n```"
	row := func(surface, proof string) *pyjson.Object {
		return pyjson.O("surface", surface, "required_behavioral_proof", proof, "regression_anchor", sentinel)
	}
	block := func(rows ...any) string {
		t.Helper()
		raw, err := pyjson.Encode(rows, pyjson.Unicode)
		if err != nil {
			t.Fatal(err)
		}
		return fence + string(raw) + endFence
	}
	valid := row("CLI", "go test ./... => exit 0")
	inspection := row(sentinel, "cat main.go => "+sentinel)
	for _, tc := range []struct{ name, action, instructions, reason string }{
		{"missing section", "handoff_engineer", sentinel, "Proof Matrix: missing section"},
		{"bad fence", "handoff_engineer", fence + sentinel, "Proof Matrix: broken JSON block"},
		{"bad JSON", "handoff_engineer", fence + sentinel + endFence, "Proof Matrix: broken JSON block"},
		{"empty block", "handoff_engineer", fence + "[]" + endFence, "Proof Matrix: broken JSON block"},
		{"invalid fields", "handoff_engineer", block(valid, pyjson.O("surface", sentinel)), "Proof Matrix: row 2: invalid fields"},
		{"missing separator", "handoff_engineer", block(valid, row(sentinel, "go test "+sentinel)), "Proof Matrix: row 2: missing \" => \" separator"},
		{"empty outcome", "handoff_engineer", block(valid, row(sentinel, "go test => ")), "Proof Matrix: row 2: procedure not concrete"},
		{"vague procedure", "handoff_engineer", block(row(sentinel, sentinel+" => exit 0")), "Proof Matrix: row 1: procedure not concrete"},
		{"uncovered surfaces", "handoff_engineer", block(valid, inspection, row("other", "cat main.go => "+sentinel), inspection), "Proof Matrix: row 2: only source inspection"},
		{"supplemental row", "handoff_engineer", block(inspection, row(sentinel, "go test ./... => exit 0")), ""},
		{"invalid action", sentinel, sentinel, "planning synthesis action must be handoff_engineer or human_attention"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := result(tc.action)
			answer.Set("instructions", tc.instructions)
			_, err := Validate(PlanningSynthesis, answer, nil)
			if tc.reason == "" && err == nil {
				return
			}
			if err == nil || err.Error() != tc.reason || strings.Contains(err.Error(), sentinel) {
				t.Fatalf("diagnostic = %v, want %q", err, tc.reason)
			}
		})
	}
}

func TestPlanningCandidateValidation(t *testing.T) {
	candidate := pyjson.O("action", "handoff_engineer", "summary", "Small change", "minimal_approach", "Reuse the entry point",
		"touched_paths", []any{"app.go"}, "unrequested_scope_to_avoid", []any{}, "proof_matrix", []any{}, "human_attention_reason", nil)
	if _, err := Validate(PlanningCandidate, candidate, nil); err != nil {
		t.Fatal(err)
	}
	for key, wrong := range map[string]any{
		"action": "open_pr", "summary": " ", "minimal_approach": 1, "touched_paths": []any{12},
		"unrequested_scope_to_avoid": nil, "proof_matrix": []any{pyjson.O("surface", "API")},
		"human_attention_reason": false, "instructions": "unexpected",
	} {
		modified := candidate.Copy()
		modified.Set(key, wrong)
		if _, err := Validate(PlanningCandidate, modified, nil); err == nil {
			t.Fatalf("accepted invalid candidate field %s", key)
		}
	}
}

func TestCandidateVerificationOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
		valid          bool
	}{
		{"paired", `{"commands":[{"command":"go test ./...","exit_code":0}]}`, true},
		{"summarized", `{"commands":["go build ./...","go vet ./..."],"outcomes":{"checks":"Both commands completed. Manual smoke test was not run."}}`, true},
		{"descriptive run summary", `{"commands":["fixture check"],"outcomes":["Run 1: 42 fixtures, no results matched the failure filter."]}`, true},
		{"summary with follow-up", `{"commands":["go test ./..."],"outcomes":["All tests passed, but smoke was not run."]}`, true},
		{"grouped scheduled test", `{"commands":["go test ./..."],"outcomes":{"tests":"Tests are to be run."}}`, false},
		{"grouped scheduled checks", `{"commands":["go test ./...","go vet ./..."],"outcomes":["The checks are to be run in CI."]}`, false},
		{"grouped pending verification", `{"commands":["go test ./...","go vet ./..."],"outcomes":["Verification is still pending."]}`, false},
		{"grouped skipped smoke", `{"commands":["fixture check","smoke test"],"outcomes":["42 fixtures matched; smoke tests were skipped."]}`, true},
		{"grouped inapplicable smoke", `{"commands":["fixture check","browser smoke"],"outcomes":["42 fixtures matched. Browser smoke check was not applicable."]}`, true},
		{"grouped pending with pointer", `{"commands":["go test ./...","go vet ./..."],"outcomes":["Verification is still pending. See tmp/test.log."]}`, false},
		{"missing", `{"commands":["go test ./..."]}`, false},
		{"pointer only", `{"commands":["go test ./..."],"outcomes":["See tmp/test.log."]}`, false},
		{"never run", `{"commands":["go test ./..."],"outcomes":["The command was never run."]}`, false},
		{"not recorded", `{"commands":[{"command":"go test ./...","outcome":"The exit status was not recorded."}]}`, false},
		{"future instruction", `{"commands":["go test ./..."],"outcomes":["Run the tests and confirm they pass."]}`, false},
		{"pending", `{"commands":["go test ./..."],"outcomes":["Pending."]}`, false},
		{"no commands", `{"findings":"Observed local behavior"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := pyjson.Decode([]byte(tc.evidence))
			if err != nil {
				t.Fatal(err)
			}
			err = ValidateSubmissionEvidence(Object(value))
			if (err == nil) != tc.valid || err != nil && !strings.Contains(err.Error(), "concrete outcome") {
				t.Fatalf("ValidateSubmissionEvidence returned %v, valid=%v", err, tc.valid)
			}
			pr := result("open_pr")
			pr.Set("title", "Fixture PR")
			pr.Set("body", "Reviewers can see the verification results.")
			_, err = Validate("pr_preparation", pr, pyjson.O("submission_evidence", value))
			if (err == nil) != tc.valid || err != nil && !strings.Contains(err.Error(), "concrete outcome") {
				t.Fatalf("PR preparation validation returned %v, valid=%v", err, tc.valid)
			}
		})
	}
}

func TestRecordedVerificationOutcomes(t *testing.T) {
	const command = "go test ./..."
	commands := []any{command}
	pr := result("open_pr")
	pr.Set("title", "Fixture PR")
	pr.Set("body", "Reviewers can see the verification results.")
	for _, tc := range []struct {
		outcome string
		valid   bool
	}{
		{"Tests were not run. Then verify the results.", false},
		{"Tests were not run. Then verify 2 results.", false},
		{"Tests were not run. Then verify 26 screenshots.", false},
		{"Tests were not run. Then verify whether it passed.", false},
		{"Tests were not run. Run 3 commands above.", false},
		{"Not run. Then rerun with 2 workers.", false},
		{"Build and test summary. The checks were not run.", false},
		{"Verification is still pending; CI will handle it.", false},
		{"Pass/fail status is in tmp/review-result.json.", false},
		{"Failure details are in tmp/a.log", false},
		{"Not run yet. See CI.", false},
		{"The checks were skipped. Details follow.", false},
		{"Tests were not executed; the reviewer can run them.", false},
		{"No results recorded. Follow the commands above.", false},
		{"Pass or fail status is in tmp/a.log", false},
		{"Passed or failed status is in tmp/a.log", false},
		{"Whether it passed is in tmp/a.log", false},
		{"Success/failure is recorded in tmp/a.log", false},
		{"Success or failure is in tmp/x.log", false},
		{"Test failures, if any, are in tmp/a.log", false},
		{"Whether the tests passed is in tmp/x.log", false},
		{"Unit tests passed. Integration tests were not run.", true},
		{"Not run on iOS; 26 screenshots reviewed on Android.", true},
		{"Mocks regenerated with no changes. E2E not run.", true},
		{"Android check not applicable; the generated files are unchanged.", true},
		{"The database check was skipped. The migration file matches the schema dump.", true},
		{"iOS not run. Worktree clean.", true},
		{"No whitespace errors. Contract tests were not run.", true},
		{"DB tests were not run. The generated client is identical to the committed one.", true},
		{"Migration not run on production; applied cleanly to the scratch database.", true},
		{"Emulator not run; screenshot matches the mock.", true},
		{"Run 1: 42 fixtures matched. Smoke tests were not run.", true},
		{"Passed; full log in tmp/a.log", true},
		{"Failed as expected; output in tmp/a.log", true},
		{"Passed with pass/fail counts in tmp/a.log", true},
		{"Passed; success/failure counts in tmp/a.log", true},
		{"12 passed, 0 failed (tmp/a.log)", true},
		{"5m37s", true},
		{"unchanged from base", true},
		{"Median elapsed time: 5ms. iOS not run.", true},
		{"Android tests took 5m37s. iOS not run.", true},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			for _, shape := range []struct {
				name     string
				evidence *pyjson.Object
			}{
				{"grouped", pyjson.O("commands", []any{command, "go vet ./..."}, "outcomes", []any{tc.outcome})},
				{"paired", pyjson.O("commands", commands, "outcomes", []any{tc.outcome})},
				{"record", pyjson.O("commands", []any{pyjson.O("command", command, "outcome", tc.outcome)})},
				{"string", pyjson.O("commands", commands, "outcomes", tc.outcome)},
				{"object", pyjson.O("commands", commands, "outcomes", pyjson.O("checks", tc.outcome))},
			} {
				t.Run(shape.name, func(t *testing.T) {
					err := ValidateSubmissionEvidence(shape.evidence)
					if (err == nil) != tc.valid || err != nil && !strings.Contains(err.Error(), "concrete outcome") {
						t.Errorf("ValidateSubmissionEvidence returned %v, valid=%v", err, tc.valid)
					}
					_, err = Validate("pr_preparation", pr, pyjson.O("submission_evidence", shape.evidence))
					if (err == nil) != tc.valid || err != nil && !strings.Contains(err.Error(), "concrete outcome") {
						t.Errorf("PR preparation validation returned %v, valid=%v", err, tc.valid)
					}
				})
			}
		})
	}
}
