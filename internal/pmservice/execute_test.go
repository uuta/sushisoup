package pmservice

import (
	"bytes"
	"fmt"
	"github.com/uuta/sushisoup/internal/store"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestAgyInteractiveProviderPrompt(t *testing.T) {
	checkout := filepath.Join("..", "..")
	tips, err := os.ReadFile(filepath.Join(checkout, "app", "provider_tips", "agy.txt"))
	require.NoError(t, err)
	require.Contains(t, string(tips), "durable\nacknowledgment")
	for _, path := range []string{checkout, ""} {
		prompt, err := reviewprocess.InteractiveProviderPrompt(path, "Engineer assignment", "agy")
		require.NoError(t, err)
		require.Equal(t, "Engineer assignment\n\n"+string(tips), prompt)
	}
}

func executeFixture(t *testing.T, kind string) (*worker, *pyjson.Object, *MockStore, *MockModel) {
	t.Helper()
	root := isolate(t)
	tips := filepath.Join(root, "app", "provider_tips")
	require.NoError(t, os.MkdirAll(tips, 0755))
	for _, engine := range []string{"codex", "claude", "opencode", "sakana"} {
		require.NoError(t, os.WriteFile(filepath.Join(tips, engine+".txt"), nil, 0600))
	}
	input, err := pyjson.Decode([]byte(executeInputJSON))
	require.NoError(t, err)
	db, model := NewMockStore(t), NewMockModel(t)
	now := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	w := &worker{db: db, owner: "owner", serviceCwd: root, tipsCheckout: root, d: Dependencies{Now: func() time.Time { return now }, Model: model, Lookup: func(string) (string, bool) { return "", false }}}
	job := pyjson.O("step_execution_id", passID, "run_generation", "generation", "step_kind", kind, "input", input, "input_sha256", executeInputHash, "deadline_at", now.Add(20*time.Millisecond).Format(time.RFC3339Nano))
	return w, job, db, model
}

func executeResult(action string) *pyjson.Object {
	return pyjson.O("action", action, "summary", "PM contract complete", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", nil)
}

func checkExecuteOptions(t *testing.T, w *worker, job *pyjson.Object, o reviewprocess.Options) {
	t.Helper()
	kind := text(job, "step_kind")
	require.Equal(t, w.serviceCwd, o.ServiceDir)
	require.Equal(t, w.serviceCwd, o.Worktree)
	require.Equal(t, filepath.Join(w.serviceCwd, "tmp", "pm-step-executions", passID), o.LogDir)
	schema := filepath.Join(w.serviceCwd, "tmp", "pm-step-executions", passID+".schema.json")
	raw, err := os.ReadFile(schema)
	require.NoError(t, err)
	require.Equal(t, executeSchemas[kind], string(raw))
	prompt := strings.Replace(executePrompts[kind], "{{default_contract}}", pmprotocol.DefaultContract(), 1)
	// Literals replace app.review_process.cli_argv and app.model_settings.recorded_policy.
	argv := []string{"codex", "exec", "--ignore-user-config", "--ephemeral", "--json", "-m", "gpt-6.1-sol", "-c", `model_reasoning_effort="low"`, "-s", "read-only", "--output-schema", schema, "-"}
	engine := "codex"
	if job.Get("engine") == "claude" {
		engine = "claude"
		prompt += executeClaudeSuffix
		// Literal replaces app.review_process.cli_argv for the recorded Claude policy.
		argv = []string{"claude", "-p", "--model", "claude-opus-5-5", "--effort", "medium", "--output-format", "stream-json", "--verbose", "--json-schema", executeSchemas[kind], "--permission-mode", "dontAsk", "--tools", "Read,Grep,Glob,Bash", "--allowedTools", "Read", "Grep", "Glob", "Bash(git show:*)", "Bash(git diff:*)", "Bash(git log:*)", "Bash(git status:*)", "--disable-slash-commands", "--settings", `{"disableAllHooks":true}`, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--no-session-persistence"}
	}
	require.Equal(t, engine, o.Engine)
	require.Equal(t, argv, o.Argv)
	require.Equal(t, prompt, o.Prompt)
	// runModel forwards the short remaining deadline, rather than a production timeout.
	require.WithinDuration(t, time.Now().Add(20*time.Millisecond), o.Deadline, 100*time.Millisecond)
	require.NotNil(t, o.LookupEnv)
	require.Nil(t, o.Cancelled, "SIGTERM does not cancel the in-flight model")
}

func TestPMExecute(t *testing.T) {
	for _, name := range []string{"planning", "triage", "review_selection", "fix_handoff", "pr_preparation", "attention", "null-policy", "claude"} {
		t.Run("pm-execute-"+name, func(t *testing.T) {
			kind := name
			if name == "attention" || name == "null-policy" || name == "claude" {
				kind = "planning"
			}
			w, job, db, model := executeFixture(t, kind)
			w.d.runtimeEnvFile = &runtimeenv.FileIdentity{Path: "/fixture/loaded-env"}
			result := executeResult("handoff_engineer")
			switch name {
			case "triage":
				job.Set("input", pyjson.O("next_step", "open_pr", "review_status", "clean", "source_review_status", "clean", "review_summary", "Clean reviewed branch"))
				// Literal replaces app.pm_step_service's deterministic triage projection.
				result = pyjson.O("action", "prepare_pr", "summary", "Clean reviewed branch", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", nil)
			case "review_selection":
				result = pyjson.O("action", "select_review", "summary", "Standard fixture", "workflow_identifier", "noninteractive", "workflow_version", "v1", "configuration", pyjson.O(), "human_attention_reason", nil)
			case "pr_preparation":
				result = pyjson.O("action", "open_pr", "summary", "Ready", "instructions", nil, "title", "Fixture PR 日本語", "body", "Verified body", "human_attention_reason", nil)
			case "attention":
				result = executeResult("human_attention")
				result.Set("human_attention_reason", "  Owner decision  ")
			case "null-policy":
				job.Set("engine", nil)
				job.Set("model", nil)
				job.Set("effort", nil)
			case "claude":
				job.Set("engine", "claude")
				job.Set("model", "claude-opus-5-5")
				job.Set("effort", "medium")
			}
			complete := db.EXPECT().PMComplete(passID, "owner", "generation", fixtureJSON(t, result)).Return(fixtureRow[store.PMStep](t, job), nil).Once()
			if kind != "triage" {
				started := db.EXPECT().PMRecordProcess(passID, "owner", "generation", 123, 123).Return(nil).Once()
				call := model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
					checkExecuteOptions(t, w, job, o)
					require.Same(t, w.d.runtimeEnvFile, o.RuntimeEnvFile)
					require.NoError(t, o.OnStarted(123, 123))
					require.NoError(t, o.Validate(result))
					return result, nil
				}).Once()
				complete.NotBefore(started, call)
			}
			require.NoError(t, w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd))
			if name == "attention" {
				job.Set("state", "completed")
				job.Set("effect_state", "pending")
				job.Set("result", result)
				begin := db.EXPECT().PMBeginEffect(passID).Return(fixtureRow[store.PMStep](t, job), nil).Once().NotBefore(complete)
				// Literal replaces app.pm_steps.finish_human_effect's stripped reason.
				db.EXPECT().PMFinishHuman(passID, "Owner decision").Return(nil).Once().NotBefore(begin)
				applied, err := w.apply(passRepo(), fixtureRow[store.PMRun](t, passRun()), fixtureRow[store.PMStep](t, job))
				require.NoError(t, err)
				require.True(t, applied)
			}
		})
	}
}

func TestPMExecuteRefusals(t *testing.T) {
	for _, name := range []string{"owner-changed", "deadline", "nul-result", "no-attention-reason", "python-whitespace", "record-process-refused"} {
		t.Run("pm-execute-"+name, func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			result := executeResult("handoff_engineer")
			// Literals replace app.pm_step_service.execute's failure classification.
			code, uncertain := "invalid_final_result", false
			switch name {
			case "owner-changed", "record-process-refused":
				code, uncertain = "execution_ownership_changed", true
			case "deadline":
				code = "deadline_exceeded"
			case "nul-result":
				code = "UntranslatableCharacter"
				result.Set("summary", "\x00")
			case "no-attention-reason":
				result.Set("action", "human_attention")
			case "python-whitespace":
				result.Set("summary", "\x1c")
			}
			var startedErr error
			if name == "record-process-refused" {
				startedErr = &reviewprotocol.Error{Code: code, Uncertain: true}
			}
			started := db.EXPECT().PMRecordProcess(passID, "owner", "generation", 123, 123).Return(startedErr).Once()
			call := model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				checkExecuteOptions(t, w, job, o)
				if err := o.OnStarted(123, 123); err != nil {
					return nil, err
				}
				if name == "deadline" {
					return nil, &reviewprotocol.Error{Code: "deadline_exceeded"}
				}
				if name == "no-attention-reason" || name == "python-whitespace" {
					// reviewprocess owns conversion of validator errors to invalid_final_result.
					require.Error(t, o.Validate(result))
					return nil, &reviewprotocol.Error{Code: "invalid_final_result"}
				}
				require.NoError(t, o.Validate(result))
				return result, nil
			}).Once()
			failed := db.EXPECT().PMFail(passID, "owner", "generation", code, uncertain).Return(nil).Once().NotBefore(call, started)
			if name == "owner-changed" {
				failed.NotBefore(db.EXPECT().PMComplete(passID, "owner", "generation", fixtureJSON(t, result)).Return(nil, nil).Once())
			}
			if name == "nul-result" {
				failed.NotBefore(db.EXPECT().PMComplete(passID, "owner", "generation", fixtureJSON(t, result)).Return(nil, &pgconn.PgError{Code: "22P05"}).Once())
			}
			require.Error(t, w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd))
		})
	}
}

func TestPMStreamFailureCodes(t *testing.T) {
	// Literals replace app.review_process.run_cli and app.pm_step_service.execute.
	for _, code := range []string{"malformed_stream", "nonzero_exit", "provider_failure", "provider_sign_in_failed", "missing_or_duplicate_terminal", "truncated_stream", "event_limit_exceeded", "output_limit_exceeded", "descendants_remaining", "deadline_exceeded", "invalid_final_result"} {
		t.Run(code, func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			sentinel := &reviewprotocol.Error{Code: code}
			call := model.EXPECT().Run(mock.Anything).Return(nil, sentinel).Once()
			db.EXPECT().PMFail(passID, "owner", "generation", code, false).Return(nil).Once().NotBefore(call)
			require.ErrorIs(t, w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd), sentinel)
		})
	}
}

func TestPMClaudeResultFailureCodes(t *testing.T) {
	if err := exec.Command("/usr/bin/unshare", "--user", "--map-current-user", "--mount", "/usr/bin/bwrap",
		"--unshare-pid", "--ro-bind", "/", "/", "--", "/bin/true").Run(); err != nil {
		t.Skipf("Linux sandbox unavailable: %v", err)
	}
	for _, tc := range []struct {
		status, exit int
		code         string
	}{
		{401, 1, "provider_sign_in_failed"},
		{500, 1, "nonzero_exit"},
		{500, 0, "provider_failure"},
	} {
		t.Run(fmt.Sprintf("%d/exit%d", tc.status, tc.exit), func(t *testing.T) {
			w, job, db, _ := executeFixture(t, "planning")
			job.Set("engine", "claude")
			job.Set("model", "claude-opus-5-5")
			job.Set("effort", "medium")
			job.Set("deadline_at", w.d.Now().Add(5*time.Second).Format(time.RFC3339Nano))
			env := map[string]string{"HOME": w.serviceCwd, "PATH": w.serviceCwd + ":/usr/bin:/bin"}
			w.d.Lookup = func(key string) (string, bool) { v, ok := env[key]; return v, ok }
			w.d.Model = &reviewprocess.Runner{}
			fixture := fmt.Sprintf("#!/bin/sh\n/bin/cat >/dev/null\nprintf '%%s\\n' '{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"api_error_status\":%d}'\nexit %d\n", tc.status, tc.exit)
			require.NoError(t, os.WriteFile(filepath.Join(w.serviceCwd, "claude"), []byte(fixture), 0700))
			started := db.EXPECT().PMRecordProcess(passID, "owner", "generation", mock.Anything, mock.Anything).Return(nil).Once()
			db.EXPECT().PMFail(passID, "owner", "generation", tc.code, false).Return(nil).Once().NotBefore(started)
			require.Equal(t, tc.code, errorCode(w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd)))
		})
	}
}

func TestPMExecuteSIGTERM(t *testing.T) {
	t.Run("pm-execute-sigterm", func(t *testing.T) {
		w, job, db, model := executeFixture(t, "planning")
		job.Set("agent_run_id", "run")
		job.Set("engine", "claude")
		job.Set("model", "claude-opus-5-5")
		job.Set("effort", "medium")
		serviceCwd, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		t.Chdir(serviceCwd)
		for rel, body := range map[string]string{
			"go.mod":                       "module github.com/uuta/sushisoup\n",
			"app/config/repositories.yml":  "decoy config",
			"app/provider_tips/claude.txt": "decoy tips",
		} {
			require.NoError(t, os.MkdirAll(filepath.Dir(rel), 0700))
			require.NoError(t, os.WriteFile(rel, []byte(body), 0600))
		}
		home := t.TempDir()
		configPath := filepath.Join(home, ".config/sushisoup/repositories.yml")
		require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0700))
		require.NoError(t, os.WriteFile(configPath, []byte("repositories: []"), 0600))
		signals := make(chan os.Signal)
		result := executeResult("handoff_engineer")
		run, repo := passRun(), passRepo()
		repo.WorkspaceRoot = w.serviceCwd
		db.EXPECT().Close().Once()
		held := db.EXPECT().PMAdvisoryLock().Return(true, nil).Once()
		recovered := db.EXPECT().PMRecover().Return(nil).Once().NotBefore(held)
		expired := db.EXPECT().PMExpire().Return(nil).Once().NotBefore(recovered)
		runs := db.EXPECT().PMRuns().Return(nil, nil).Once().NotBefore(expired)
		claim := db.EXPECT().PMClaim("owner").Return(fixtureRow[store.PMStep](t, job), nil).Once().NotBefore(runs)
		lookup := db.EXPECT().PMRunID("run").Return(fixtureRow[store.PMRun](t, run), nil).Once().NotBefore(claim)
		recorded := db.EXPECT().PMRecordProcess(passID, "owner", "generation", 123, 123).Return(nil).Once()
		call := model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
			require.Equal(t, serviceCwd, o.ServiceDir)
			require.Equal(t, filepath.Join(repo.WorkspaceRoot, ".worktrees/1"), o.Worktree)
			require.Contains(t, o.Prompt, "For an interactive Engineer assignment, use Bash")
			require.NotContains(t, o.Prompt, "decoy tips")
			require.NoError(t, o.OnStarted(123, 123))
			signals <- syscall.SIGTERM
			require.Nil(t, o.Cancelled)
			require.NoError(t, o.Validate(result))
			return result, nil
		}).Once().NotBefore(lookup)
		db.EXPECT().PMComplete(passID, "owner", "generation", fixtureJSON(t, result)).Return(fixtureRow[store.PMStep](t, job), nil).Once().NotBefore(call, recorded)
		d := w.d
		d.Home = func() (string, error) { return home, nil }
		d.Config = func(path string) ([]config.Repository, error) {
			require.Equal(t, configPath, path)
			return []config.Repository{repo}, nil
		}
		d.Open = func() (Store, error) { return db, nil }
		d.UUID = func() (string, error) { return "owner", nil }
		d.Signals = func() (<-chan os.Signal, func()) { return signals, func() {} }
		var stderr bytes.Buffer
		require.Equal(t, 0, Run([]string{"--once"}, ".", d, io.Discard, &stderr), stderr.String())
		require.Empty(t, stderr.String())
	})
}

func TestPMOpencodeSchemaAtModelBoundary(t *testing.T) {
	for _, kind := range []string{"planning", "review_selection", "fix_handoff", "pr_preparation"} {
		t.Run(kind, func(t *testing.T) {
			w, job, _, model := executeFixture(t, kind)
			job.Set("engine", "opencode")
			job.Set("model", "anthropic/model")
			job.Set("effort", "high")
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				require.Equal(t, "opencode", o.Engine)
				require.Contains(t, o.Argv, "--standalone")
				require.True(t, strings.HasSuffix(o.Prompt, executeSchemas[kind]))
				require.Contains(t, o.Prompt, "git status")
				return nil, nil
			}).Once()
			_, err := w.runModel(fixtureRow[store.PMStep](t, job), w.serviceCwd, time.Second)
			require.NoError(t, err)
		})
	}
}

func TestPMSakanaSchemaAtModelBoundary(t *testing.T) {
	for _, kind := range []string{"planning", "review_selection", "triage", "fix_handoff", "pr_preparation"} {
		t.Run(kind, func(t *testing.T) {
			w, job, _, model := executeFixture(t, kind)
			job.Set("engine", "sakana")
			job.Set("model", "fugu-max")
			job.Set("effort", "xhigh")
			home := t.TempDir()
			env, err := runtimeenv.Resolve(func() (string, error) { return w.serviceCwd, nil },
				[]string{"HOME=owner", runtimeenv.FileKey + "="}, func() (string, error) { return home, nil })
			require.NoError(t, err)
			w.d.sakanaHome = env.SakanaHome
			schema, err := pmprotocol.Schema(kind, job.Get("input").(*pyjson.Object))
			require.NoError(t, err)
			raw, err := pyjson.Encode(schema, pyjson.ASCII)
			require.NoError(t, err)
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				require.Equal(t, "sakana", o.Engine)
				resolved, err := o.SakanaHome()
				require.NoError(t, err)
				require.Equal(t, filepath.Join(home, "owner"), resolved)
				require.Contains(t, o.Argv, "--deny-network")
				require.True(t, strings.HasSuffix(o.Prompt, "Return only JSON matching this schema:\n"+string(raw)))
				require.Contains(t, o.Prompt, "git status")
				return nil, nil
			}).Once()
			// Triage is projected without calling a model in the deployed workflow.
			_, err = w.runModel(fixtureRow[store.PMStep](t, job), w.serviceCwd, time.Second)
			require.NoError(t, err)
		})
	}
}

func TestPRFormatCorrection(t *testing.T) {
	const request = "recorded request"
	head := strings.Repeat("a", 40)
	for _, mode := range []string{"rejection", "correction", "local HEAD changed", "request changed"} {
		t.Run(mode, func(t *testing.T) {
			w, job, db, model := executeFixture(t, "pr_preparation")
			input := object(job.Get("input"))
			input.Set("head_sha", head)
			job.Set("pr_format_request", request)
			if mode == "rejection" {
				bad := executeResult("REJECTED-PROVIDER-TEXT")
				model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
					require.Error(t, o.Validate(bad))
					return nil, &reviewprotocol.Error{Code: "invalid_final_result"}
				}).Once()
				const rule = "PR preparation action must be open_pr or human_attention"
				db.EXPECT().PMRejectPRFormat(passID, "owner", "generation", request, rule).Return(nil).Once()
				require.EqualError(t, w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd), rule)
				return
			}
			const rule = "open_pr requires a visible outcome lead before verification evidence"
			job.Set("result", pyjson.O("pr_format_reason", rule, "review_request", request))
			job.Set("dedupe_key", "step:fixture:retry")
			actual := head
			if mode == "local HEAD changed" {
				actual = strings.Repeat("b", 40)
			}
			if mode == "request changed" {
				job.Set("pr_format_request", "changed request")
			}
			w.d.Git = filepath.Join(w.serviceCwd, "git-fixture")
			require.NoError(t, os.WriteFile(w.d.Git, []byte("#!/bin/sh\nprintf '%s\\n' '"+actual+"'\n"), 0700))
			if mode != "correction" {
				db.EXPECT().PMFail(passID, "owner", "generation", "request_or_head_changed", false).Return(nil).Once()
				require.Error(t, w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd))
				model.AssertNotCalled(t, "Run", mock.Anything)
				return
			}
			value := executeResult("open_pr")
			value.Set("title", "Fixture PR")
			value.Set("body", "Visible outcome")
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				initial, err := pmprotocol.Prompt("pr_preparation", input)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(o.Prompt, initial))
				require.Contains(t, o.Prompt, rule)
				require.NoError(t, o.Validate(value))
				return value, nil
			}).Once()
			db.EXPECT().PMComplete(passID, "owner", "generation", fixtureJSON(t, value)).Return(&store.PMStep{ID: passID}, nil).Once()
			require.NoError(t, w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd))
		})
	}
}
