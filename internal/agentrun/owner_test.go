package agentrun

import (
	"bytes"
	"context"
	"fmt"
	"github.com/uuta/sushisoup/internal/store"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func ciArguments(classification string) []string {
	return []string{"--repo", "o/r", "--issue", "1", "--failure-key", "0123456789abcdef", "--classification", classification, "--summary", "Fixture failure", "--evidence-ref", "tmp/ci.log"}
}
func runOwner(t *testing.T, name string, args []string, d Dependencies) (int, string, string) {
	t.Helper()
	var out, errout bytes.Buffer
	code := Run(name, args, t.TempDir(), d, &out, &errout)
	return code, out.String(), errout.String()
}
func ownerDB(t *testing.T, owner bool) (*MockStore, Dependencies) {
	t.Helper()
	db := newSelectedStore(t)
	db.EXPECT().Close().Once()
	return db, Dependencies{Open: func(got bool) (Store, error) { require.Equal(t, owner, got); return db, nil }}
}
func TestOwnerArguments(t *testing.T) {
	for _, name := range []string{"model-settings", "provision-labels", "record-ci-failure-classification", "mark-blocked", "mark-pr-open", "engineer-result"} {
		base := []string{}
		if name == "mark-blocked" || name == "mark-pr-open" {
			base = markArguments(name)
		}
		if name == "engineer-result" {
			base = engineerArguments()
		}
		if name == "model-settings" {
			base = []string{"set", "engineer", "codex", "gpt-6.1-sol", "medium"}
		}
		if name == "record-ci-failure-classification" {
			base = ciArguments("valid_must_fix")
		}
		cases := map[string][]string{"commands-" + name + "-help": {"--help"}, "commands-" + name + "-unknown-flag": append(append([]string{}, base...), "--unknown-flag")}
		for i := 0; i < len(base); i += 2 {
			if strings.HasPrefix(base[i], "--") {
				cases["commands-"+name+"-missing-"+strings.TrimPrefix(base[i], "--")] = append(append([]string{}, base[:i]...), base[i+2:]...)
			}
		}
		if name == "model-settings" {
			for i, args := range [][]string{{}, {"set"}, {"set", "pm"}, {"set", "pm", "codex"}, {"set", "pm", "codex", "gpt-6.1-sol"}, {"reset"}, {"catalog-add"}, {"catalog-add", "codex"}, {"catalog-add", "codex", "model"}, {"catalog-remove"}, {"catalog-remove", "codex"}} {
				cases[fmt.Sprintf("commands-model-settings-missing-position-%d", i)] = args
			}
			cases["commands-model-settings-bad-role"] = []string{"reset", "unknown"}
			cases["commands-supervisor-json-before-subcommand"] = []string{"--json", "show"}
			cases["json-value"] = []string{"show", "--json=true"}
			cases["json-set"] = append(base, "--json")
			cases["show-extra"] = []string{"show", "extra"}
			cases["unknown-subcommand"] = []string{"unknown"}
		}
		if name == "mark-blocked" || name == "mark-pr-open" || name == "engineer-result" {
			cases["commands-"+name+"-bad-int"] = append(append([]string{}, base...), "--issue=bad")
			if name == "mark-pr-open" {
				cases["commands-mark-pr-open-bad-pr"] = append(append([]string{}, base...), "--pr=bad")
			}
		}
		if name == "engineer-result" {
			cases["commands-engineer-result-summary-option"] = append(append([]string{}, base...), "--summary", "-x")
		}
		if name == "record-ci-failure-classification" {
			for _, tc := range []struct{ suffix, key, value string }{{"bad-int", "issue", "bad"}, {"bad-choice", "classification", "unknown"}, {"summary-option", "summary", "-x"}} {
				a := append([]string{}, base...)
				for i := 0; i < len(a); i += 2 {
					if a[i] == "--"+tc.key {
						a[i+1] = tc.value
					}
				}
				cases["commands-"+name+"-"+tc.suffix] = a
			}
		}
		for scenario, args := range cases {
			t.Run(scenario, func(t *testing.T) {
				db := newSelectedStore(t)
				github := NewMockGitHub(t)
				direct := NewMockDirectGitHub(t)
				d := Dependencies{Open: func(bool) (Store, error) { t.Fatal("arguments reached store"); return db, nil }, GH: github, DirectGH: direct, Home: func() (string, error) { t.Fatal("arguments reached config discovery"); return "", nil }}
				code, out, errout := runOwner(t, name, args, d)
				if strings.HasSuffix(scenario, "-help") {
					require.Equal(t, 0, code)
					require.Equal(t, "usage: sushisoup "+name+"\n", out)
					require.Empty(t, errout)
				} else {
					require.Equal(t, 2, code)
					require.Empty(t, out)
					require.Contains(t, errout, "usage: sushisoup "+name)
					require.Contains(t, errout, "error:")
					// app.model_settings.main / record_ci_failure_classification.main argparse partitions.
					switch {
					case strings.Contains(scenario, "-missing-position-"):
						require.Contains(t, errout, "required")
					case strings.Contains(scenario, "-missing-"):
						key := strings.SplitN(scenario, "-missing-", 2)[1]
						require.Contains(t, errout, "--"+key+" is required")
					case strings.HasSuffix(scenario, "-bad-role"), strings.HasSuffix(scenario, "-bad-choice"):
						require.Contains(t, errout, "invalid choice")
					case strings.HasSuffix(scenario, "-bad-int"), strings.HasSuffix(scenario, "-bad-pr"):
						require.Contains(t, errout, "invalid int")
					case strings.HasSuffix(scenario, "-summary-option"):
						require.Contains(t, errout, "expected one argument")
					}

				}
			})
		}
	}
}
func TestOwnerIdentity(t *testing.T) {
	for _, name := range []string{"model-settings", "record-ci-failure-classification", "mark-blocked", "mark-pr-open", "engineer-result"} {
		t.Run(name, func(t *testing.T) {
			db := newSelectedStore(t)
			args := []string{"show"}
			if name != "model-settings" {
				args = ciArguments("valid_must_fix")
			}
			if name == "mark-blocked" || name == "mark-pr-open" {
				args = markArguments(name)
			}
			if name == "engineer-result" {
				args = engineerArguments()
			}
			d := Dependencies{Open: func(owner bool) (Store, error) {
				require.Equal(t, name == "model-settings", owner)
				return db, &reviewprotocol.Error{Class: "IdentityError", Message: "invalid identity"}
			}, GH: NewMockGitHub(t), DirectGH: NewMockDirectGitHub(t)}
			code, out, errout := runOwner(t, name, args, d)
			wantCode := 1
			if name == "engineer-result" {
				wantCode = 2
			}
			require.Equal(t, wantCode, code)
			require.Empty(t, out)
			want := "IdentityError: invalid identity\n"
			if name == "model-settings" {
				want = "Model settings command failed: IdentityError\n"
			}
			if name == "engineer-result" {
				want = "ERROR: Engineer result NOT recorded: IdentityError\n"
			}
			require.Equal(t, want, errout)
		})
	}
	// Provisioning has no identity or database dependency, proven by its success cases.
}
func TestModelSettingsCLI(t *testing.T) {
	// app.model_settings.show/main: fixed snapshot replaces the Python text/JSON oracle.
	snapshot := pyjson.O("catalog", []*pyjson.Object{pyjson.O("engine", "codex", "model", "模型", "effort", "low")}, "roles", pyjson.O("pm.challenger", pyjson.O("default", []any{"codex", "gpt-6.1-sol", "low"}, "override", []any{"codex", "模型", "low"}, "effective", []any{"codex", "模型", "low"}), "engineer", pyjson.O("default", []any{"codex", "gpt-6.1-sol", "medium"}, "override", nil, "effective", []any{"codex", "gpt-6.1-sol", "medium"})))
	for _, format := range []string{"text", "json", "commit-failure"} {
		t.Run(format, func(t *testing.T) {
			db, d := ownerDB(t, true)
			args := []string{"show"}
			if format != "text" {
				args = append(args, "--json", "--json")
			}
			var final error
			if format == "commit-failure" {
				final = reviewprotocol.NewError(reviewprotocol.ClassOperationalError, "secret")
			}
			db.EXPECT().ModelSettings(mock.Anything, "show", []string{}, mock.Anything).RunAndReturn(func(_ context.Context, _ string, _ []string, present ...func(*store.ModelSettingsSnapshot) error) (*store.ModelSettingsSnapshot, error) {
				require.Len(t, present, 1)
				require.NoError(t, present[0](fixtureModelSettings(t, snapshot)))
				return fixtureModelSettings(t, snapshot), final
			}).Once()
			code, out, errout := runOwner(t, "model-settings", args, d)
			text := "Catalog:\n  codex/模型/low\npm.challenger: default=codex/gpt-6.1-sol/low override=codex/模型/low effective=codex/模型/low\nengineer: default=codex/gpt-6.1-sol/medium override=none effective=codex/gpt-6.1-sol/medium\n"
			if format != "text" {
				require.Equal(t, `{
  "catalog": [
    {
      "engine": "codex",
      "model": "\u6a21\u578b",
      "effort": "low"
    }
  ],
  "roles": {
    "pm.challenger": {
      "default": [
        "codex",
        "gpt-6.1-sol",
        "low"
      ],
      "override": [
        "codex",
        "\u6a21\u578b",
        "low"
      ],
      "effective": [
        "codex",
        "\u6a21\u578b",
        "low"
      ]
    },
    "engineer": {
      "default": [
        "codex",
        "gpt-6.1-sol",
        "medium"
      ],
      "override": null,
      "effective": [
        "codex",
        "gpt-6.1-sol",
        "medium"
      ]
    }
  }
}
`, out)
			} else {
				require.Equal(t, text, out)
			}
			if final == nil {
				require.Zero(t, code)
				require.Empty(t, errout)
			} else {
				require.Equal(t, 1, code)
				require.Equal(t, "Model settings command failed: OperationalError\n", errout)
			}
		})
	}
	for _, args := range [][]string{{"set", "pm.challenger", "codex", "模型", "low"}, {"reset", "pm.challenger"}, {"catalog-add", "codex", "模型", "low", "medium"}, {"catalog-remove", "codex", "模型", "low"}, {"catalog-remove", "codex", "模型"}, {"set", "engineer", "claude", "claude-opus-5-5", "low"}} {
		t.Run(strings.Join(args, "/"), func(t *testing.T) {
			db, d := ownerDB(t, true)
			d.ModelList = func(context.Context, string) ([]byte, error) { t.Fatal("unexpected model list call"); return nil, nil }
			if args[0] == "set" {
				db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, pyjson.O("catalog", []*pyjson.Object{pyjson.O("engine", args[2], "model", args[3], "effort", args[4])})), nil).Once()
				db.EXPECT().ModelSettings(mock.Anything, args[0], args[1:]).Return(nil, nil).Once()
			} else {
				db.EXPECT().ModelSettings(mock.Anything, args[0], args[1:], mock.Anything).Return(nil, nil).Once()
			}
			code, out, errout := runOwner(t, "model-settings", args, d)
			require.Zero(t, code)
			require.Empty(t, out)
			require.Empty(t, errout)
		})
	}
}
func TestCIClassificationCLI(t *testing.T) {
	for _, classification := range []string{"valid_must_fix", "retryable_external", "needs_user_judgment", "obsolete"} {
		t.Run("commands-ci-"+classification, func(t *testing.T) {
			db, d := ownerDB(t, false)
			direct := NewMockDirectGitHub(t)
			d.DirectGH = direct
			d.GH = NewMockGitHub(t)
			db.EXPECT().ReadCIFailures("selected-run").Return(fixtureRows[store.CIFailure](t, []*pyjson.Object{pyjson.O("failure_key", "other"), pyjson.O("failure_key", "0123456789abcdef", "pr_number", 7, "head_sha", strings.Repeat("a", 40))}), nil).Once()
			head := strings.Repeat("a", 40)
			if classification == "obsolete" {
				head = strings.Repeat("b", 40)
			}
			direct.EXPECT().Run([]string{"pr", "view", "7", "--repo", "o/r", "--json", "headRefOid"}).Return(gh.Result{Out: `{"headRefOid":"` + head + `"}`}, nil).Once()
			user := ""
			args := ciArguments(classification)
			if classification == "needs_user_judgment" {
				user = "Approve fixture change"
				args = append(args, "--user-action", user)
			}
			db.EXPECT().CommandClassifyCI("selected-run", "0123456789abcdef", classification, "Fixture failure", []string{"tmp/ci.log"}, user).Return(fixtureRow[store.CIFailure](t, pyjson.O("failure_key", "0123456789abcdef", "classification", classification, "head_sha", strings.Repeat("a", 40))), nil).Once()
			code, out, errout := runOwner(t, "record-ci-failure-classification", args, d)
			// app.record_ci_failure_classification.main.
			require.Zero(t, code)
			require.Empty(t, out)
			require.Equal(t, "o/r#1: CI failure 0123456789abcdef classification="+classification+" head="+strings.Repeat("a", 40)+"\n", errout)
		})
	}
}
func TestCIClassificationRefusals(t *testing.T) {
	for _, kind := range []string{"obsolete-current", "superseded", "missing-key", "gh-failure", "malformed-json", "no-head", "non-object", "missing-gh", "timeout", "different-classification", "missing-user-action", "raw-success", "raw-failure", "list-error", "store-error", "empty-output", "null-head", "empty-head", "failure-empty-stderr"} {
		t.Run("commands-ci-refuse-"+kind, func(t *testing.T) {
			db, d := ownerDB(t, false)
			direct := NewMockDirectGitHub(t)
			d.DirectGH = direct
			d.GH = NewMockGitHub(t)
			args := ciArguments("valid_must_fix")
			rows := []*pyjson.Object{pyjson.O("failure_key", "0123456789abcdef", "pr_number", 7, "head_sha", strings.Repeat("a", 40))}
			var listErr error
			if kind == "list-error" {
				listErr = reviewprotocol.NewError(reviewprotocol.ClassDatabaseError, "list failed")
			}
			if kind == "missing-key" {
				rows = nil
			}
			db.EXPECT().ReadCIFailures("selected-run").Return(fixtureRows[store.CIFailure](t, rows), listErr).Once()
			result := gh.Result{Out: `{"headRefOid":"` + strings.Repeat("a", 40) + `"}`}
			var directErr error
			wantCode := 2
			want := "usage:"
			switch kind {
			case "timeout":
				directErr = reviewprotocol.NewError(reviewprotocol.ClassTimeoutError, "gh timed out after 30s: gh pr view 7")
				wantCode, want = 1, "TimeoutError: gh timed out after 30s"
			case "obsolete-current":
				args = ciArguments("obsolete")
				want = "obsolete is invalid"
			case "superseded":
				result.Out = `{"headRefOid":"` + strings.Repeat("b", 40) + `"}`
				want = "Classify it obsolete instead"
			case "missing-key":
				want = "was not found"
			case "gh-failure":
				result.Code = 1
				result.Err = "  "
				want = "could not verify current PR head:"
			case "failure-empty-stderr":
				result.Code = 1
				want = "gh pr view failed"
			case "malformed-json":
				result.Out = "{"
				want = "malformed JSON"
			case "no-head":
				result.Out = "{}"
				want = "no headRefOid"
			case "empty-output":
				result.Out = ""
				want = "no headRefOid"
			case "null-head":
				result.Out = `{"headRefOid":null}`
				want = "no headRefOid"
			case "empty-head":
				result.Out = `{"headRefOid":""}`
				want = "no headRefOid"
			case "non-object":
				result.Out = "[]"
				wantCode = 1
				want = "AttributeError:"
			case "missing-gh":
				directErr = reviewprotocol.NewError(reviewprotocol.ClassFileNotFoundError, "missing gh")
				wantCode = 1
				want = "FileNotFoundError:"
			case "raw-success", "raw-failure":
				result.Err = string([]byte{255})
				if kind == "raw-failure" {
					result.Code = 1
				}
				wantCode = 1
				want = "UnicodeDecodeError:"
			case "different-classification", "missing-user-action", "store-error":
				classification := "valid_must_fix"
				message := "already has a different classification"
				cls := "RuntimeError"
				if kind == "missing-user-action" {
					classification = "needs_user_judgment"
					args = ciArguments(classification)
					message = "needs_user_judgment requires an exact user_action"
					cls = "ValueError"
				}
				if kind == "store-error" {
					cls = "DatabaseError"
					message = "write failed"
					wantCode = 1
				}
				db.EXPECT().CommandClassifyCI("selected-run", "0123456789abcdef", classification, "Fixture failure", []string{"tmp/ci.log"}, "").Return(nil, reviewprotocol.NewError(reviewprotocol.Class(cls), message)).Once()
				want = message
			case "list-error":
				wantCode = 1
				want = "DatabaseError: list failed"
			}
			if kind != "missing-key" && kind != "list-error" {
				direct.EXPECT().Run([]string{"pr", "view", "7", "--repo", "o/r", "--json", "headRefOid"}).Return(result, directErr).Once()
			}
			code, out, errout := runOwner(t, "record-ci-failure-classification", args, d)
			require.Equal(t, wantCode, code)
			require.Empty(t, out)
			require.Contains(t, errout, want)
		})
	}
}
func TestCIArgumentForms(t *testing.T) {
	for _, variant := range []string{"equals", "repeated"} {
		t.Run("commands-record-ci-failure-classification-arguments-"+variant, func(t *testing.T) {
			db, d := ownerDB(t, false)
			direct := NewMockDirectGitHub(t)
			d.DirectGH = direct
			args := append(ciArguments("valid_must_fix"), "--evidence-ref", "tmp/extra.log")
			summary := "Fixture failure"
			if variant == "equals" {
				summary = "-x"
				for i := 0; i < len(args); i += 2 {
					if args[i] == "--summary" {
						args[i+1] = summary
					}
				}
				var equal []string
				for i := 0; i < len(args); i += 2 {
					equal = append(equal, args[i]+"="+args[i+1])
				}
				args = equal
			} else {
				args = append([]string{"--repo", "other/repo", "--issue", "2", "--summary", "old"}, args...)
			}
			db.EXPECT().ReadCIFailures("selected-run").Return(fixtureRows[store.CIFailure](t, []*pyjson.Object{pyjson.O("failure_key", "0123456789abcdef", "pr_number", 7, "head_sha", "aaa")}), nil).Once()
			direct.EXPECT().Run([]string{"pr", "view", "7", "--repo", "o/r", "--json", "headRefOid"}).Return(gh.Result{Out: `{"headRefOid":"aaa"}`}, nil).Once()
			db.EXPECT().CommandClassifyCI("selected-run", "0123456789abcdef", "valid_must_fix", summary, []string{"tmp/ci.log", "tmp/extra.log"}, "").Return(fixtureRow[store.CIFailure](t, pyjson.O("failure_key", "0123456789abcdef", "classification", "valid_must_fix", "head_sha", "aaa")), nil).Once()
			code, out, errout := runOwner(t, "record-ci-failure-classification", args, d)
			require.Zero(t, code)
			require.Empty(t, out)
			require.Equal(t, "o/r#1: CI failure 0123456789abcdef classification=valid_must_fix head=aaa\n", errout)
		})
	}
}
func TestProvisionLabels(t *testing.T) {
	// app.provision_labels.LABEL_DEFINITIONS: literal replaces the Python oracle.
	labels := [][3]string{{"status:ready", "1f883d", "Ready for the sushisoup launcher to claim"}, {"status:in-progress", "fbca04", "Sushisoup run is active before PR opening"}, {"status:pr-open", "0969da", "Sushisoup is watching an open PR"}, {"status:ready-to-merge", "0e8a16", "Verified PR is ready to merge"}, {"status:blocked", "d93f0b", "Sushisoup run needs human/external action"}, {"attention:ci-failed", "b60205", "Current PR head has failed required CI"}, {"attention:conflict", "b60205", "Current PR conflicts with its base"}, {"attention:review", "d876e3", "Current PR has review attention"}, {"observation", "c5def5", "Engineer observation candidate; not queued for sushisoup"}, {"release-blocker", "d97706", "Residual review finding to triage before release; not queued for sushisoup"}}
	for _, location := range []string{"checkout", "home", "explicit", "equals", "repeated", "missing", "failed-label", "undecodable", "config-error", "identity"} {
		scenario := "commands-provision-labels-" + location
		if location == "config-error" {
			scenario = "commands-supervisor-config-error"
		}
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			checkout := filepath.Join(root, "checkout")
			require.NoError(t, os.MkdirAll(checkout, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module github.com/uuta/sushisoup\n"), 0600))
			path := filepath.Join(checkout, "app/config/repositories.yml")
			if location != "home" && location != "missing" {
				output, err := exec.Command("git", "-C", checkout, "init", "-q").CombinedOutput()
				require.NoError(t, err, string(output))
			}
			if location == "home" {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				require.NoError(t, os.WriteFile(path, []byte("invalid decoy"), 0600))
				path = filepath.Join(home, ".config/sushisoup/repositories.yaml")
			}
			if location == "explicit" || location == "config-error" {
				path = filepath.Join(root, "explicit.yml")
			}
			if location != "missing" {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				content := "repositories:\n  - full_name: o/r\n    workspace_root: " + root + "\n    default_branch: main\n  - full_name: o/disabled\n    workspace_root: " + root + "\n    default_branch: main\n    enabled: false\n"
				if location == "config-error" {
					content = "{}"
				}
				require.NoError(t, os.WriteFile(path, []byte(content), 0600))
			}
			args := []string{}
			switch location {
			case "explicit", "config-error":
				args = []string{"--config", path}
			case "equals":
				args = []string{"--config=" + path}
			case "repeated":
				args = []string{"--config", "missing.yml", "--config", path}
			}
			github := NewMockGitHub(t)
			db := newSelectedStore(t)
			direct := NewMockDirectGitHub(t)
			d := Dependencies{Get: func(string) string { return "" }, GH: github, DirectGH: direct, Home: func() (string, error) { return home, nil }, Open: func(bool) (Store, error) { t.Fatal("provisioning opened store"); return db, nil }}
			if location != "missing" && location != "config-error" {
				var previous *mock.Call
				for i, l := range labels {
					r := gh.Result{}
					if location == "failed-label" && i == 0 {
						r.Code = 1
						r.Err = "fixture label failure\n"
					}
					if location == "undecodable" {
						r.Err = string([]byte{255})
					}
					call := github.EXPECT().Run([]string{"label", "create", l[0], "--repo", "o/r", "--color", l[1], "--description", l[2], "--force"}).Return(r).Once()
					if previous != nil {
						call.NotBefore(previous)
					}
					previous = call
					if location == "undecodable" {
						break
					}
				}
			}
			var out, errout bytes.Buffer
			code := Run("provision-labels", args, checkout, d, &out, &errout)
			require.Empty(t, out.String())
			switch location {
			case "missing":
				require.Equal(t, 1, code)
				require.Contains(t, errout.String(), "FileNotFoundError:")
			case "config-error":
				require.Equal(t, 1, code)
				require.Equal(t, "ConfigError: Config missing "+"\x27repositories\x27 list: "+path+"\n", errout.String())
			case "failed-label":
				require.Equal(t, 2, code)
				require.Equal(t, "WARN: could not provision \x27status:ready\x27 on o/r: fixture label failure\nERROR: label provisioning incomplete: o/r\n", errout.String())
			case "undecodable":
				require.Equal(t, 1, code)
				require.Contains(t, errout.String(), "UnicodeDecodeError:")
			default:
				require.Zero(t, code)
				require.Empty(t, errout.String())
			}
		})
	}
}

func TestRunMutationSelectorRefusesBeforeEffects(t *testing.T) {
	const one = "11111111-1111-4111-8111-111111111111"
	const two = "22222222-2222-4222-8222-222222222222"
	a := store.LauncherRun{ID: one, Parent: "main", Branch: "feat/1", Run: store.Run{Status: "engineering"}}
	b := store.LauncherRun{ID: two, Parent: "develop", Branch: "feat/1-22222222", Run: store.Run{Status: "reviewing"}}
	for _, tc := range []struct {
		command string
		args    []string
	}{
		{"engineer-result", engineerArguments()},
		{"mark-pr-open", markArguments("mark-pr-open")},
		{"mark-blocked", markArguments("mark-blocked")},
		{"record-ci-failure-classification", ciArguments("valid_must_fix")},
	} {
		t.Run(tc.command, func(t *testing.T) {
			for _, id := range []string{"", two} {
				db, github := NewMockStore(t), NewMockGitHub(t)
				args := tc.args
				refusal := store.AmbiguousRuns("o/r", 1, []store.LauncherRun{a, b})
				if id != "" {
					args = append(append([]string{}, args...), "--run", id)
					refusal = fmt.Errorf("the supplied run does not belong to the supplied issue")
				}
				db.EXPECT().ResolveRun(mock.Anything, id, "o/r", 1).Return(store.LauncherRun{}, refusal).Once()
				db.EXPECT().Close().Once()
				code, _, errout := runOwner(t, tc.command, args, Dependencies{Open: func(bool) (Store, error) { return db, nil }, GH: github})
				require.Equal(t, 2, code)
				require.Contains(t, errout, refusal.Error())
			}
		})
	}
}
