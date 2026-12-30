package pmservice

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func isolate(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
		t.Setenv(key, "")
	}
	for _, key := range []string{"HOME", "PATH", "TMPDIR"} {
		t.Setenv(key, root)
	}
	return root
}

func TestEntryDeadline(t *testing.T) {
	root := isolate(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	db := NewMockStore(t)
	// Literal replaces app.pm_step_service.execute before model startup.
	db.EXPECT().PMFail("step", "", "generation", "deadline_exceeded_before_start", false).Return(nil).Once()
	w := worker{db: db, d: Dependencies{Now: func() time.Time { return now }, Model: NewMockModel(t)}}
	err := w.execute(fixtureRow[store.PMStep](t, pyjson.O("step_execution_id", "step", "run_generation", "generation", "step_kind", "planning", "deadline_at", now.Format(time.RFC3339Nano))), root)
	var execution *reviewprotocol.Error
	if !errors.As(err, &execution) || execution.Code != "deadline_exceeded_before_start" {
		t.Fatal(err)
	}
}
func TestConfigFailurePrecedesStoreAndLock(t *testing.T) {
	root := isolate(t)
	d := Dependencies{Paths: func(dir string) (string, string, error) {
		if dir != root {
			t.Fatal(dir)
		}
		return root, root, nil
	}, Config: func(string) ([]config.Repository, error) { return nil, errors.New("broken config") }, Open: func() (Store, error) { t.Fatal("opened DB before config"); return nil, nil }}
	var stderr bytes.Buffer
	if got := Run([]string{"--config", filepath.Join(root, "config.yml"), "--lock-file", filepath.Join(root, "lock")}, root, d, io.Discard, &stderr); got != 1 {
		t.Fatal(got)
	}
}
func TestEngineerPromptHasNoHeadlessLimit(t *testing.T) {
	root := isolate(t)
	if err := os.MkdirAll(filepath.Join(root, "app", "provider_tips"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "provider_tips", "claude.txt"), []byte("tips\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	prompt, err := reviewprocess.InteractiveProviderPrompt(root, "contract", "claude")
	if err != nil || prompt != "contract\n\ntips\n" {
		t.Fatalf("%q %v", prompt, err)
	}
	headless, err := reviewprocess.ProviderPrompt(root, "contract", "claude", "")
	if err != nil || !strings.Contains(headless, "Bash accepts only") {
		t.Fatal("missing PM tool limit")
	}
	policy := []string{"claude", "model 日本語", "medium"}
	argv, err := engineerArgv(policy, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	require.Equal(t, []string{"--model", "model 日本語", "--effort", "medium", "--dangerously-skip-permissions", "--no-chrome", "--settings"}, argv[:len(argv)-1])
	var settings map[string]any
	require.NoError(t, json.Unmarshal([]byte(argv[len(argv)-1]), &settings))
	require.Equal(t, map[string]any{
		"tui":                               "default",
		"skipDangerousModePermissionPrompt": true,
		"sandbox":                           map[string]any{"enabled": false},
		"env": map[string]any{
			"DISABLE_AUTOUPDATER":                  "1",
			"CLAUDE_CODE_DISABLE_ALTERNATE_SCREEN": "1",
			"CLAUDE_CODE_EFFORT_LEVEL":             "medium",
			"CLAUDE_CODE_AUTO_COMPACT_WINDOW":      "300000",
		},
	}, settings)
}
func TestSplitlinesAndQuote(t *testing.T) {
	_ = isolate(t)
	want := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	got := splitlines("a\r\nb\vc\fd\x1ce\x1df\x1eg\u0085h\u2028i\u2029j\n")
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatal(got)
	}
	if quoteBranch("feat/a 日本語") != "feat%2Fa%20%E6%97%A5%E6%9C%AC%E8%AA%9E" {
		t.Fatal(quoteBranch("feat/a 日本語"))
	}
}

func TestMatchingPRPythonInteger(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int
		fail  bool
	}{{"true", 1, false}, {`" 7 "`, 7, false}, {"NaN", 0, true}} {
		t.Run(tc.value, func(t *testing.T) {
			_ = isolate(t)
			raw := `[{"number":` + tc.value + `,"head":{"repo":{"full_name":"unit/repo"},"user":{"login":"unit"},"ref":"feature","sha":"head"},"base":{"ref":"main","repo":{"full_name":"unit/repo"}}}]`
			w := worker{d: Dependencies{GH: gh.Func(func([]string) gh.Result { return gh.Result{Out: raw} })}}
			got, err := w.matchingPR(fixtureRow[store.PMRun](t, pyjson.O("repository_full_name", "unit/repo", "branch_name", "feature", "parent_branch", "main")), "head")
			if tc.fail {
				if err == nil {
					t.Fatal("non-finite PR number accepted")
				}
				return
			}
			if err != nil || got == nil || got.number != tc.want {
				t.Fatalf("number=%v error=%v", got, err)
			}
		})
	}
}

func TestMatchingPRStopsAtHeadMismatch(t *testing.T) {
	_ = isolate(t)
	w := worker{d: Dependencies{GH: gh.Func(func([]string) gh.Result {
		return gh.Result{Out: `[{"number":7,"head":{"repo":{"full_name":"unit/repo"},"user":{"login":"unit"},"ref":"feature","sha":"other"},"base":"unreadable"}]`}
	})}}
	_, err := w.matchingPR(fixtureRow[store.PMRun](t, pyjson.O("repository_full_name", "unit/repo", "branch_name", "feature", "parent_branch", "main")), "head")
	var refusal *prNotAttempted
	if !errors.As(err, &refusal) || refusal.Code != "pr_coordinates_mismatch" {
		t.Fatalf("read base after mismatched head: %v", err)
	}
}

func TestFailureRetryDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		handled  bool
		retryErr error
	}{
		{name: "retried", handled: true},
		{name: "fence-changed", handled: true},
		{name: "retry-failed", retryErr: errors.New("retry transaction failed")},
		{name: "excluded"},
		{name: "second-failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			run := passRun()
			failure := pyjson.O("step_execution_id", passID, "step_kind", "planning", "error_code", "queue_deadline_exceeded", "dedupe_key", "original")
			if tc.name == "second-failure" {
				failure.Set("dedupe_key", "original:retry")
			}
			db.EXPECT().PMExpire().Return(nil).Once()
			db.EXPECT().PMRuns().Return(fixtureRows[store.PMRun](t, []*pyjson.Object{run}), nil).Once()
			db.EXPECT().ReadPMRun(fixtureRunID(1)).Return(fixtureRow[store.PMRun](t, run), nil).Once()
			db.EXPECT().PMFailures(fixtureRunID(1)).Return(fixtureRows[store.PMStep](t, []*pyjson.Object{failure, pyjson.O("step_execution_id", "never")}), nil).Once()
			db.EXPECT().PMRetryBeforeStart(passID).Return(tc.handled, tc.retryErr).Once()
			if !tc.handled && tc.retryErr == nil {
				db.EXPECT().PMBlock(passID, mock.MatchedBy(func(reason string) bool {
					return strings.Contains(reason, "queue_deadline_exceeded") && (tc.name != "second-failure" || strings.Contains(reason, "retry already made"))
				}), "queue_deadline_exceeded", true, (*store.DeliveryReceipt)(nil)).Return(true, nil).Once()
			}
			w := worker{db: db, d: Dependencies{}, errout: io.Discard}
			worked, err := w.pass([]config.Repository{passRepo()})
			require.Equal(t, tc.retryErr, err)
			require.True(t, worked)
		})
	}
}

func TestUnsupportedEngineerEngine(t *testing.T) {
	_, err := engineerArgv([]string{"unknown", "model", "low"}, t.TempDir())
	require.EqualError(t, err, "unsupported Engineer engine")
}
