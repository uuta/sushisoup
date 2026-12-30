package pmservice

import (
	"errors"
	"github.com/uuta/sushisoup/internal/store"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func handoffFixture(t *testing.T) (*worker, *MockStore, *MockHerdr, config.Repository, *pyjson.Object, *pyjson.Object, *pyjson.Object) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app/provider_tips"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app/provider_tips/codex.txt"), nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app/provider_tips/claude.txt"), nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app/provider_tips/opencode.txt"), []byte("opencode tips"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".worktrees/1"), 0755))
	db := NewMockStore(t)
	h := NewMockHerdr(t)
	run := passRun()
	object(run.Get("metadata")).Set("orchestration_generation", passID)
	run.Set("runner_id", "runner")
	run.Set("machine_id", "machine")
	run.Set("branch_name", "feat/1")
	id := pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "agent_name", "eng-unit", "terminal_id", "term")
	for _, f := range id.Fields {
		run.Set("herdr_"+f.Key, f.Value)
	}
	job := passJob("planning", "pending")
	job.Set("run_generation", passID)
	job.Set("input", pyjson.O("issue_title", "Fixture", "issue_url", "https://example.invalid/1", "issue_contract", "Contract", "base_sha", strings.Repeat("a", 40)))
	job.Set("result", pyjson.O("action", "handoff_engineer", "instructions", "Implement"))
	w := &worker{db: db, serviceCwd: root, tipsCheckout: root, errout: io.Discard, d: Dependencies{Home: func() (string, error) { return root, nil }, NewHerdr: func(session, engine, cwd string) (Herdr, error) { require.Equal(t, root, cwd); return h, nil }}}
	return w, db, h, config.Repository{FullName: "o/r", Enabled: true, WorkspaceRoot: root, MainCheckoutPath: root}, run, job, id
}
func receiptState(state string) any {
	return mock.MatchedBy(func(o *store.DeliveryReceipt) bool { return o.StepID == passID && o.State == state })
}
func TestHerdrHandoff(t *testing.T) {
	for _, name := range []string{"stored", "first-binding", "legacy", "pending-receipt", "uncertain-receipt", "rollback-created", "rollback-existing", "rollback-durable", "start-rearm", "start-not-ready", "identity-mismatch", "claude", "opencode", "agy-variable", "agy-fixed", "blocked-after-submit", "nonfinite-evidence", "sigterm-effect"} {
		t.Run("pm-herdr-"+name, func(t *testing.T) {
			w, db, h, cfg, run, job, id := handoffFixture(t)
			w.tipsCheckout = ""
			w.serviceCwd, _ = filepath.EvalSymlinks(t.TempDir())
			w.d.NewHerdr = func(_, _, cwd string) (Herdr, error) {
				require.Equal(t, w.serviceCwd, cwd)
				return h, nil
			}
			policy := []string{"codex", "gpt-6.1-sol", "medium"}
			var expected error
			if name == "legacy" {
				run.Set("herdr_terminal_id", nil)
				_, err := w.handoff(cfg, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job), "instructions")
				require.Equal(t, "LegacyIdentity", class(err))
				return
			}
			if name == "pending-receipt" || name == "uncertain-receipt" {
				state := strings.TrimSuffix(name, "-receipt")
				object(run.Get("metadata")).Set("engineer_delivery", pyjson.O("step_id", passID, "state", state))
				_, err := w.handoff(cfg, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job), "instructions")
				require.Equal(t, "DeliveryUncertain", class(err))
				return
			}
			first := name != "stored" && name != "blocked-after-submit" && name != "nonfinite-evidence"
			if first {
				for _, f := range id.Fields {
					run.Set("herdr_"+f.Key, nil)
				}
				object(run.Get("metadata")).Set("engineer_terminal_backend", "herdr")
				opened := herdr.Opened{Identity: *fixtureRow[herdr.SessionIdentity](t, id), Created: name != "rollback-existing"}
				h.EXPECT().Open(filepath.Join(cfg.WorkspaceRoot, ".worktrees/1"), cfg.WorkspaceRoot).Return(opened, nil).Once()
				if strings.HasPrefix(name, "rollback-") {
					sentinel := errors.New("identity write refused")
					db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, fixtureRow[herdr.SessionIdentity](t, id), receiptState("created")).Return(nil, sentinel).Once()
					durable := run.Copy()
					if name == "rollback-durable" {
						durable.Set("herdr_session", "new-session")
					} else {
						h.EXPECT().Rollback(opened).Return(nil).Once()
					}
					db.EXPECT().ReadPMRun(fixtureRunID(1)).Return(fixtureRow[store.PMRun](t, durable), nil).Once()
					_, err := w.handoff(cfg, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job), "instructions")
					require.ErrorIs(t, err, sentinel)
					return
				}
				if name == "claude" {
					policy = []string{"claude", "claude-opus-5-5", "high"}
				}
				if name == "opencode" {
					policy = []string{"opencode", "anthropic/recorded-model", "high"}
					t.Setenv("TMPDIR", filepath.Join(cfg.WorkspaceRoot, ".worktrees/1"))
				}
				switch name {
				case "agy-variable":
					policy = []string{"agy", "gemini-4-carbon", "high"}
				case "agy-fixed":
					policy = []string{"agy", "gemini-pro-orchestrator", "default"}
				}
				recorded := db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, fixtureRow[herdr.SessionIdentity](t, id), receiptState("created")).Return(policy, nil).Once()
				var configPath string
				if name == "identity-mismatch" {
					expected = herdr.Failure(herdr.ClassDeliveryNotAttempted, "no ready acknowledgement", nil)
					h.EXPECT().PrepareBoundEnvironment(*fixtureRow[herdr.SessionIdentity](t, id), "runner", "machine", "").Return(expected).Once().NotBefore(recorded)
					db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), mock.MatchedBy(func(receipt *store.DeliveryReceipt) bool {
						return receipt.State == "created" && receipt.StartAttempted != nil && !*receipt.StartAttempted
					})).Return(policy, nil).Once()
					_, err := w.handoff(cfg, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job), "instructions")
					require.ErrorIs(t, err, expected)
					return
				}
				env := h.EXPECT().PrepareBoundEnvironment(*fixtureRow[herdr.SessionIdentity](t, id), "runner", "machine", mock.Anything).Run(func(_ herdr.SessionIdentity, _, _, path string) {
					configPath = path
					if name != "opencode" {
						require.Empty(t, path)
						return
					}
					t.Cleanup(func() { os.Remove(path) })
					actual, err := filepath.EvalSymlinks(path)
					require.NoError(t, err)
					require.False(t, strings.HasPrefix(actual, cfg.WorkspaceRoot+string(os.PathSeparator)))
					raw, err := os.ReadFile(path)
					require.NoError(t, err)
					require.JSONEq(t, `{"update":"disable","agents":{"build":{"model":"anthropic/recorded-model#high"}}}`, string(raw))
					info, err := os.Stat(path)
					require.NoError(t, err)
					require.Equal(t, os.FileMode(0600), info.Mode().Perm())
				}).Return(nil).Once().NotBefore(recorded)
				starting := db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), receiptState("starting")).Return(policy, nil).Once().NotBefore(env)
				if name == "start-rearm" {
					expected = herdr.Failure(herdr.ClassStartNotAttempted, "busy", nil)
				}
				if name == "start-not-ready" {
					expected = herdr.Failure(herdr.ClassDeliveryNotAttempted, "not ready", nil)
				}
				// Literal argv replaces app.review_process.engineer_command.
				h.EXPECT().StartBound(*fixtureRow[herdr.SessionIdentity](t, id), mock.MatchedBy(func(argv []string) bool {
					agySettings := `{"altScreenMode":"never","enableTerminalSandbox":false,"artifactReviewPolicy":"always-proceed","notifications":false,"showFeedbackSurvey":false,"trustedWorkspaces":[` + strconv.Quote(filepath.Join(cfg.WorkspaceRoot, ".worktrees/1")) + `]}`
					switch name {
					case "agy-variable":
						return slices.Equal([]string{"--model", "gemini-4-carbon", "--effort", "high", "--dangerously-skip-permissions", "--settings", agySettings}, argv)
					case "agy-fixed":
						return slices.Equal([]string{"--model", "gemini-pro-orchestrator", "--dangerously-skip-permissions", "--settings", agySettings}, argv)
					case "opencode":
						return slices.Equal([]string{"--standalone", "--auto"}, argv)
					case "claude":
						return argv[0] == "--model" && argv[1] == policy[1]
					}
					return slices.Equal([]string{"-m", "gpt-6.1-sol", "-c", `model_reasoning_effort="medium"`, "-c", "check_for_update_on_startup=false", "-c", "model_auto_compact_token_limit=300000", "-c", `model_auto_compact_token_limit_scope="total"`, "-a", "never", "-s", "danger-full-access"}, argv)
				})).Run(func(herdr.SessionIdentity, []string) {
					if name == "opencode" {
						_, err := os.Stat(configPath)
						require.NoError(t, err, "configuration must survive environment preparation")
					}
					if name == "sigterm-effect" {
						w.stop.Store(true)
					}
				}).Return(expected).Once().NotBefore(starting)
				if expected != nil {
					state := "created"
					if name == "start-not-ready" {
						state = "starting"
					}
					db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), receiptState(state)).Return(policy, nil).Once()
					_, err := w.handoff(cfg, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job), "instructions")
					require.ErrorIs(t, err, expected)
					return
				}
			}
			delivery := pyjson.O("submit", pyjson.O("agent_status", "working"), "session_id", "observed-cli-session")
			blocker := ""
			if name == "blocked-after-submit" {
				blocker = "Inspect dialog"
				delivery.Set("inspection_blocker", blocker)
			}
			if name == "nonfinite-evidence" {
				delivery.Set("precheck", pyjson.O("manifest_version", math.NaN()))
			}
			h.EXPECT().DeliverBound(*fixtureRow[herdr.SessionIdentity](t, id), mock.MatchedBy(func(prompt string) bool {
				return ((name != "opencode" && policy[0] != "agy") || strings.Contains(prompt, "For an interactive Engineer assignment")) && strings.Contains(prompt, "Stop any background processes started for verification before submitting results.") && strings.HasPrefix(prompt, "instructions") && strings.Contains(prompt, "--step "+passID) && strings.Contains(prompt, "--generation "+passID) && strings.Contains(prompt, "--base-sha "+strings.Repeat("a", 40))
			})).Return(fixtureDelivery(t, delivery), nil).Once()
			var persist error
			if name == "nonfinite-evidence" {
				persist = &pgconn.PgError{Code: "22P02"}
			}
			db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), mock.MatchedBy(func(r *store.DeliveryReceipt) bool {
				return r.State == "delivered" && r.SessionID == "observed-cli-session"
			})).Return(policy, persist).Once()
			got, err := w.handoff(cfg, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job), "instructions")
			if persist != nil {
				require.ErrorIs(t, err, persist)
			} else {
				require.NoError(t, err)
				require.Equal(t, fixtureDelivery(t, delivery), got)
			}
			if name == "sigterm-effect" {
				require.True(t, w.stop.Load())
			}
		})
	}
}
func TestHerdrDeliveryFailureReceipt(t *testing.T) {
	for _, className := range []string{"MissingAgent", "ReplacedAgent", "ServerAbsent", "DeliveryNotAttempted", "DeliveryUncertain"} {
		t.Run(className, func(t *testing.T) {
			w, db, h, cfg, run, job, id := handoffFixture(t)
			failure := herdr.Failure(reviewprotocol.Class(className), "failure", pyjson.O("precheck", "evidence"))
			h.EXPECT().DeliverBound(*fixtureRow[herdr.SessionIdentity](t, id), mock.Anything).Return(herdr.Delivery{}, failure).Once()
			state := "not_attempted"
			if className == "DeliveryUncertain" {
				state = "uncertain"
			}
			db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), mock.MatchedBy(func(r *store.DeliveryReceipt) bool {
				return r.State == state && r.Error == failure.Code && protocolDocument(r.Payload).Get("precheck") == "evidence"
			})).Return(nil, nil).Once()
			_, err := w.handoff(cfg, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job), "instructions")
			require.ErrorIs(t, err, failure)
		})
	}
}
func TestHerdrEffectOutcomes(t *testing.T) {
	for _, name := range []string{"missing", "replaced", "legacy", "deferred-retry", "pending-receipt", "nonfinite-evidence", "blocked-webhook"} {
		t.Run("pm-herdr-"+name, func(t *testing.T) {
			w, db, h, cfg, run, job, id := handoffFixture(t)
			db.EXPECT().PMExpire().Return(nil).Once()
			db.EXPECT().PMRuns().Return(fixtureRows[store.PMRun](t, []*pyjson.Object{run}), nil).Once()
			db.EXPECT().ReadPMRun(fixtureRunID(1)).RunAndReturn(func(string) (*store.PMRun, error) { return fixtureRow[store.PMRun](t, run), nil }).Times(2)
			db.EXPECT().PMFailures(fixtureRunID(1)).Return(nil, nil).Once()
			db.EXPECT().PMEffects(fixtureRunID(1)).Return(fixtureRows[store.PMStep](t, []*pyjson.Object{job}), nil).Once()
			db.EXPECT().PMBeginEffect(passID).Return(fixtureRow[store.PMStep](t, job), nil).Once()
			className := map[string]string{"missing": "MissingAgent", "replaced": "ReplacedAgent", "legacy": "LegacyIdentity", "deferred-retry": "ServerAbsent", "pending-receipt": "DeliveryUncertain", "blocked-webhook": "MissingAgent"}[name]
			if name == "pending-receipt" {
				object(run.Get("metadata")).Set("engineer_delivery", pyjson.O("step_id", passID, "state", "pending"))
			} else if name == "legacy" {
				run.Set("herdr_terminal_id", nil)
			} else if name == "nonfinite-evidence" {
				h.EXPECT().DeliverBound(*fixtureRow[herdr.SessionIdentity](t, id), mock.Anything).Return(fixtureDelivery(t, pyjson.O("precheck", pyjson.O("manifest_version", math.NaN()))), nil).Once()
				db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), receiptState("delivered")).Return(nil, &pgconn.PgError{Code: "22P02"}).Once()
			} else {
				failure := herdr.Failure(reviewprotocol.Class(className), "failure", nil)
				h.EXPECT().DeliverBound(*fixtureRow[herdr.SessionIdentity](t, id), mock.Anything).Return(herdr.Delivery{}, failure).Once()
				db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), mock.Anything).Return(nil, nil).Once()
			}
			if name == "deferred-retry" {
				db.EXPECT().PMDefer(passID, passID).Return(nil).Once()
				db.EXPECT().PMClaim("").Return(nil, nil).Once()
			} else {
				uncertain := name == "pending-receipt" || name == "nonfinite-evidence"
				code := map[string]string{"missing": "missing_agent", "replaced": "replaced_agent", "legacy": "legacy_run", "pending-receipt": "effect_delivery_uncertain", "nonfinite-evidence": "effect_InvalidTextRepresentation", "blocked-webhook": "missing_agent"}[name]
				db.EXPECT().PMBlock(passID, mock.Anything, code, uncertain, mock.Anything).Run(func(_ string, reason, _ string, _ bool, _ *store.DeliveryReceipt) {
					run.Set("status", "blocked")
					run.Set("block_reason", reason)
				}).Return(true, nil).Once()
				if !uncertain {
					db.EXPECT().ReadPMRun(fixtureRunID(1)).RunAndReturn(func(string) (*store.PMRun, error) { return fixtureRow[store.PMRun](t, run), nil }).Once()
					g := NewMockGitHub(t)
					g.EXPECT().Run(mock.Anything).Return(gh.Result{}).Once()
					w.d.GH = g
					w.d.Lookup = func(string) (string, bool) { return "", false }
					if name == "blocked-webhook" {
						w.d.Lookup = func(string) (string, bool) { return "https://example.invalid/webhook", true }
						sl := NewMockSlack(t)
						w.d.Slack = sl
					}
				}
			}
			_, err := w.pass([]config.Repository{cfg})
			require.NoError(t, err)
		})
	}
}

func TestHerdrApplyDelivery(t *testing.T) {
	for _, blocker := range []string{"", "Inspect dialog"} {
		t.Run(map[bool]string{false: "stored", true: "blocked-after-submit"}[blocker != ""], func(t *testing.T) {
			w, db, h, cfg, run, job, id := handoffFixture(t)
			db.EXPECT().PMBeginEffect(passID).Return(fixtureRow[store.PMStep](t, job), nil).Once()
			delivered := h.EXPECT().DeliverBound(*fixtureRow[herdr.SessionIdentity](t, id), mock.Anything).Return(fixtureDelivery(t, pyjson.O("inspection_blocker", blocker)), nil).Once()
			receipt := db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), receiptState("delivered")).Return(nil, nil).Once().NotBefore(delivered)
			db.EXPECT().PMFinishEngineer(passID, passID, blocker).Return(true, nil).Once().NotBefore(receipt)
			applied, err := w.apply(cfg, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job))
			require.NoError(t, err)
			require.True(t, applied)
		})
	}
}
func TestHerdrSIGTERMEffect(t *testing.T) {
	w, db, h, cfg, run, job, id := handoffFixture(t)
	signals := make(chan os.Signal)
	db.EXPECT().Close().Once()
	db.EXPECT().PMAdvisoryLock().Return(true, nil).Once()
	db.EXPECT().PMRecover().Return(nil).Once()
	db.EXPECT().PMExpire().Return(nil).Once()
	db.EXPECT().PMRuns().Return(fixtureRows[store.PMRun](t, []*pyjson.Object{run}), nil).Once()
	db.EXPECT().ReadPMRun(fixtureRunID(1)).Return(fixtureRow[store.PMRun](t, run), nil).Times(3)
	db.EXPECT().PMFailures(fixtureRunID(1)).Return(nil, nil).Once()
	db.EXPECT().PMEffects(fixtureRunID(1)).Return(fixtureRows[store.PMStep](t, []*pyjson.Object{job}), nil).Once()
	db.EXPECT().PMBeginEffect(passID).Return(fixtureRow[store.PMStep](t, job), nil).Once()
	// Inject SIGTERM while the external effect is in flight; the receipt and finish must still commit.
	delivered := h.EXPECT().DeliverBound(*fixtureRow[herdr.SessionIdentity](t, id), mock.Anything).Run(func(herdr.SessionIdentity, string) { signals <- syscall.SIGTERM }).Return(herdr.Delivery{}, nil).Once()
	receipt := db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), receiptState("delivered")).Return(nil, nil).Once().NotBefore(delivered)
	finished := db.EXPECT().PMFinishEngineer(passID, passID, "").Return(true, nil).Once().NotBefore(receipt)
	db.EXPECT().PMClaim("owner").Return(nil, nil).Once().NotBefore(finished)
	d := w.d
	d.Paths = func(string) (string, string, error) { return w.serviceCwd, w.serviceCwd, nil }
	d.Config = func(string) ([]config.Repository, error) { return []config.Repository{cfg}, nil }
	d.Open = func() (Store, error) { return db, nil }
	d.UUID = func() (string, error) { return "owner", nil }
	d.Signals = func() (<-chan os.Signal, func()) { return signals, func() {} }
	require.Equal(t, 0, Run([]string{"--config", "config", "--lock-file", filepath.Join(w.serviceCwd, "lock")}, w.serviceCwd, d, io.Discard, io.Discard))
}
