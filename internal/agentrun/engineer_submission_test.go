package agentrun

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

// app.engineer_result.main: acknowledgment bytes replace json.dumps(sort_keys=True).
func TestEngineerAcknowledgment(t *testing.T) {
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprint(replay), func(t *testing.T) {
			db, d := ownerDB(t, false)
			d.GH = NewMockGitHub(t)
			d.Slack = NewMockSlack(t)
			row := pyjson.O("submission_id", "accepted", "payload_sha256", "digest", "result_kind", "candidate")
			if replay {
				db.EXPECT().SubmitEngineer(mock.Anything, true).Return(fixtureRow[store.EngineerAcknowledgment](t, row), false, nil).Once()
			} else {
				// A blocked result takes the short, unprepared path; stale notification context suppresses effects.
				row.Set("result_kind", "blocked")
				row.Set("run_generation", engineerGeneration)
				db.EXPECT().SubmitEngineer(mock.Anything, true).Return(nil, false, nil).Once()
				f := newEngineerFixture(t)
				d.Git = f.d.Git
				d.Environment = f.d.Environment
				db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, f.run), nil).Once()
				db.EXPECT().EngineerStep(engineerStep).Return(fixtureRow[store.PMStep](t, f.step), nil).Once()
				db.EXPECT().SubmitEngineer(mock.Anything, false).Return(fixtureRow[store.EngineerAcknowledgment](t, row), true, nil).Once()
				db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, f.run), nil).Once()
				args := engineerArguments()
				args[9] = f.base
				args[11] = f.head
				args[13] = "blocked"
				args = append(args, "--summary", "Fixture blocker")
				var out, errout bytes.Buffer
				code := Run("engineer-result", args, f.tree, d, &out, &errout)
				require.Zero(t, code)
				require.Empty(t, errout.String())
				require.Equal(t, "{\"acknowledged\": true, \"payload_sha256\": \"digest\", \"replayed\": false, \"result_kind\": \"blocked\", \"submission_id\": \"accepted\"}\n", out.String())
				return
			}
			code, out, errout := runOwner(t, "engineer-result", engineerArguments(), d)
			require.Zero(t, code)
			require.Empty(t, errout)
			require.Equal(t, "{\"acknowledged\": true, \"payload_sha256\": \"digest\", \"replayed\": true, \"result_kind\": \"candidate\", \"submission_id\": \"accepted\"}\n", out)
		})
	}
}

func TestEngineerPending(t *testing.T) {
	for _, kind := range []string{"pending-applied", "pending-deadline"} {
		t.Run("commands-engineer-fence-"+kind, func(t *testing.T) {
			db, d := ownerDB(t, false)
			d.GH = NewMockGitHub(t)
			d.Slack = NewMockSlack(t)
			d.PendingHandoffTimeout = 15 * time.Millisecond
			d.PendingHandoffPollInterval = time.Millisecond
			pending := reviewprotocol.NewError(reviewprotocol.ClassEngineerHandoffPending, "engineer handoff acknowledgment is pending")
			calls := 0
			db.EXPECT().SubmitEngineer(mock.Anything, true).RunAndReturn(func(store.EngineerReport, bool) (*store.EngineerAcknowledgment, bool, error) {
				calls++
				if kind == "pending-applied" && calls == 2 {
					return &store.EngineerAcknowledgment{SubmissionID: "accepted", PayloadSHA256: "digest", Kind: "candidate"}, false, nil
				}
				return nil, false, pending
			})
			reason := "handoff is still pending; result NOT recorded; retry after acknowledgment"
			if kind == "pending-deadline" {
				db.EXPECT().BlockEngineerRejection("selected-run", engineerStep, engineerGeneration, reason).Return(nil, nil).Once()
			}
			started := time.Now()
			code, out, errout := runOwner(t, "engineer-result", engineerArguments(), d)
			require.Less(t, time.Since(started), time.Second)
			if kind == "pending-applied" {
				require.Zero(t, code)
				require.Empty(t, errout)
				require.Contains(t, out, `"acknowledged": true`)
				require.Equal(t, 2, calls)
			} else {
				require.Equal(t, 2, code)
				require.Empty(t, out)
				require.Equal(t, "ERROR: Engineer result NOT recorded: "+reason+"\n", errout)
				require.Greater(t, calls, 1)
			}
		})
	}
}

func TestEngineerCandidate(t *testing.T) {
	f := newEngineerFixture(t)
	f.reads(t)
	a := f.submission()
	f.prepareReads(t, a)
	tx := NewMockAnchorTx(t)
	standard, _ := reviewprotocol.Specification(reviewprotocol.Standard)
	light, _ := reviewprotocol.Specification(reviewprotocol.Lightweight)
	tx.EXPECT().ReviewOptions().Return(fixtureJSON(t, pyjson.O(reviewprotocol.Standard, standard, reviewprotocol.Lightweight, light)), nil).Once()
	var anchor store.PreparedReviewInput
	tx.EXPECT().AnchorPrepared(fixtureRow[store.PMRun](t, f.run).RunID, a.IDs[3], mock.Anything).Run(func(_, _ string, v store.PreparedReviewInput) { anchor = v }).Return(nil).Once()
	f.db.EXPECT().LockPMRun("selected-run", mock.Anything).RunAndReturn(func(_ string, fn func(AnchorTx, *store.PMRun) error) error {
		return fn(tx, fixtureRow[store.PMRun](t, f.run))
	}).Once()
	f.db.EXPECT().SubmitEngineer(mock.Anything, false).RunAndReturn(func(got store.EngineerReport, _ bool) (*store.EngineerAcknowledgment, bool, error) {
		raw, err := os.ReadFile(filepath.Join(f.tree, "tmp/review-executions", a.IDs[3], "candidate.json"))
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), anchor.InputSHA256)
		decoded, err := pyjson.Decode(raw)
		require.NoError(t, err)
		require.Equal(t, raw, []byte(got.Input))
		require.Equal(t, f.head, obj(decoded).Get("head_sha"))
		require.Equal(t, engineerGeneration, anchor.Generation)
		require.Equal(t, a.IDs, got.IDs)
		info, err := os.Stat(filepath.Join(f.tree, "tmp/review-executions", a.IDs[3]))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0700), info.Mode().Perm())
		info, err = os.Stat(filepath.Join(f.tree, "tmp/review-executions", a.IDs[3], "candidate.json"))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
		return &store.EngineerAcknowledgment{SubmissionID: "accepted", PayloadSHA256: "digest", Kind: "candidate"}, true, nil
	}).Once()
	report, err := parseEngineerFixtureReport(f.o, 1)
	require.NoError(t, err)
	row, created, err := submitOnce(f.db, report, f.tree, f.d)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, "accepted", row.SubmissionID)
	assertNoEngineerLocks(t, f)
}

func TestEngineerPreparedReplay(t *testing.T) {
	for _, kind := range []string{"anchor", "null-anchor", "changed-context"} {
		name := "commands-engineer-" + kind
		if kind == "predecessor-no-blocker" || kind == "large-history-error" || kind == "null-anchor" {
			name = "commands-supervisor-" + kind
		}
		t.Run(name, func(t *testing.T) {
			f := newEngineerFixture(t)
			a := f.submission()
			f.prepareReads(t, a)
			if kind == "null-anchor" {
				obj(f.run.Get("metadata")).Set("prepared_review_inputs", pyjson.O(a.IDs[3], nil))
			}
			f.anchor(t, f.run)
			request, err := prepareCandidate(f.db, a, fixtureRow[store.PMRun](t, f.run), f.tree, f.d)
			require.NoError(t, err)
			raw, err := pyjson.Encode(request, pyjson.Canonical)
			require.NoError(t, err)
			anchor := pyjson.O("run_generation", engineerGeneration, "head_sha", f.head, "input_sha256", reviewprocess.Digest(raw), "profile_options", request.Get("profile_options"))
			obj(f.run.Get("metadata")).Set("prepared_review_inputs", pyjson.O(a.IDs[3], anchor))
			if kind == "changed-context" {
				obj(f.step.Get("input")).Set("issue_contract", "Different contract")
			}
			f.prepareReads(t, a)
			tx := NewMockAnchorTx(t) // Persisted policies must be reused without reading current settings.
			f.db.EXPECT().LockPMRun("selected-run", mock.Anything).RunAndReturn(func(_ string, fn func(AnchorTx, *store.PMRun) error) error {
				return fn(tx, fixtureRow[store.PMRun](t, f.run))
			}).Once()
			replay, err := prepareCandidate(f.db, a, fixtureRow[store.PMRun](t, f.run), f.tree, f.d)
			if kind == "changed-context" {
				require.EqualError(t, err, "prepared candidate context changed")
				require.Nil(t, replay)
			} else {
				require.NoError(t, err)
				require.True(t, pyjson.Equal(request, replay))
			}
		})
	}
}

func TestEngineerFollowup(t *testing.T) {
	for _, kind := range []string{"follow-up", "evidence-only", "fix-handoff", "predecessor-no-blocker", "large-diff", "large-history-error"} {
		name := "commands-engineer-" + kind
		if kind == "predecessor-no-blocker" || kind == "large-history-error" || kind == "null-anchor" {
			name = "commands-supervisor-" + kind
		}
		t.Run(name, func(t *testing.T) {
			f := newEngineerFixture(t)
			a := f.submission()
			previousHead := f.head
			priorRequest := pyjson.O("contract", "AC", "verification", "prior test passed", "diff", "prior patch", "head_sha", previousHead, "base_sha", f.base, "reviewed_from_sha", f.base, "lenses", []any{"requirements", "correctness", "security"}, "optional_lenses", pyjson.O(), "dropped_lenses", pyjson.O())
			priorResult := pyjson.O("status", "clean", "summary", "Prior review", "must_fix", []any{}, "optional", []any{}, "verification", []any{"prior check"})
			if kind != "evidence-only" {
				f.write(t, "notes.md", "Repaired fixture behavior.\n")
				if strings.HasPrefix(kind, "large-") {
					f.write(t, "large.txt", strings.Repeat("fixture exact diff line\n", 20000))
				}
				f.git(t, "add", ".")
				f.git(t, "commit", "--quiet", "-m", "repair")
				a.Head = f.git(t, "rev-parse", "HEAD")
			}
			previous := pyjson.O("execution_id", "71990bd6-b087-449a-9be4-540b94275a00", "artifact_relative_path", "tmp/review-executions/71990bd6-b087-449a-9be4-540b94275a00", "head_sha", previousHead, "state", "completed")
			dir := filepath.Join(f.tree, str(previous.Get("artifact_relative_path")))
			require.NoError(t, os.MkdirAll(dir, 0700))
			for name, v := range map[string]*pyjson.Object{"request": priorRequest, "result": priorResult} {
				raw, err := pyjson.Encode(v, pyjson.Canonical)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(dir, name+".json"), raw, 0600))
				previous.Set(name+"_sha256", reviewprocess.Digest(raw))
			}
			f.db.EXPECT().EngineerPlanning("selected-run", engineerGeneration, true).Return(fixtureRow[store.EngineerPlan](t, f.step), nil).Once()
			f.db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, f.run), nil).Once()
			if kind == "large-diff" {
				previous = nil
			}
			f.db.EXPECT().ReviewLatestCompleted("selected-run", a.IDs[3]).Return(fixtureRow[store.ReviewExecution](t, previous), nil).Once()
			history := []any{pyjson.O("status", "clean")}
			if previous != nil {
				var historyErr error
				if kind == "large-history-error" {
					historyErr = errors.New("persisted manager candidate identity is invalid")
				}
				f.db.EXPECT().ReviewDispositionHistory("selected-run", a.IDs[3]).Return(fixtureJSON(t, history), historyErr).Once()
			}
			if kind != "large-history-error" {
				f.db.EXPECT().ReviewLineageStandard("selected-run").Return(false, nil).Once()
				f.anchor(t, f.run)
			}
			request, err := prepareCandidate(f.db, a, fixtureRow[store.PMRun](t, f.run), f.tree, f.d)
			if kind == "large-history-error" {
				require.EqualError(t, err, "persisted manager candidate identity is invalid")
				require.Nil(t, request)
			} else {
				require.NoError(t, err)
				require.Equal(t, a.Head, request.Get("head_sha"))
				if previous != nil {
					require.Equal(t, "follow_up", request.Get("review_mode"))
					require.True(t, pyjson.Equal(history, request.Get("prior_review_dispositions")))
					require.Len(t, request.Get("prior_verification_evidence"), 1)
					reviewedFrom := previousHead
					if kind == "evidence-only" {
						reviewedFrom = f.base
					}
					require.Equal(t, reviewedFrom, request.Get("reviewed_from_sha"))
				}
			}
			if strings.HasPrefix(kind, "large-") {
				path := filepath.Join(f.tree, "tmp/review-executions", a.IDs[3], "full.diff")
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Greater(t, len(raw), 256*1024)
				require.Equal(t, f.git(t, "diff", "--no-ext-diff", "--no-textconv", map[bool]string{true: f.base, false: previousHead}[previous == nil], a.Head, "--"), strings.TrimSpace(string(raw)))
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0600), info.Mode().Perm())
				if request != nil {
					descriptor := obj(request.Get("diff"))
					require.Equal(t, reviewprocess.Digest(raw), descriptor.Get("sha256"))
					require.Equal(t, len(raw), descriptor.Get("bytes"))
				}
			}
		})
	}
}

// app.engineer_result.main: notification failures never replace durable acknowledgment/rejection.
func TestEngineerNotifications(t *testing.T) {
	for _, service := range []string{"result", "rejection"} {
		for _, kind := range []string{"success", "gh-failure", "gh-undecodable", "no-webhook"} {
			t.Run("commands-engineer-"+service+"-notify-"+kind, func(t *testing.T) {
				db, d := ownerDB(t, false)
				github := NewMockGitHub(t)
				slackMock := NewMockSlack(t)
				d.GH = github
				d.Slack = slackMock
				reason := "Fixture blocker"
				if service == "rejection" {
					reason = "Engineer report rejected: base SHA does not match the Engineer assignment"
				}
				run := markRun("blocked", nil, pyjson.O("orchestration_generation", engineerGeneration, "engineer_assignment", pyjson.O("step_id", engineerStep), "engineer_submission_id", "accepted"))
				run.Set("block_reason", reason)
				args := engineerArguments()
				var previous *mock.Call
				if service == "rejection" {
					db.EXPECT().SubmitEngineer(mock.Anything, true).Return(nil, false, store.EngineerRejected("base SHA does not match the Engineer assignment")).Once()
					previous = db.EXPECT().BlockEngineerRejection("selected-run", engineerStep, engineerGeneration, "base SHA does not match the Engineer assignment").Return(fixtureRow[store.PMRun](t, run), nil).Once()
				} else {
					previous = db.EXPECT().SubmitEngineer(mock.Anything, true).Return(fixtureRow[store.EngineerAcknowledgment](t, pyjson.O("result_kind", "blocked", "submission_id", "accepted", "payload_sha256", "digest", "run_generation", engineerGeneration)), true, nil).Once()
				}
				previous = db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, run), nil).Once().NotBefore(previous)
				warning := ""
				d.Get = func(string) string {
					if kind == "no-webhook" {
						return ""
					}
					return "webhook"
				}
				result := gh.Result{}
				if kind == "gh-failure" {
					result = gh.Result{Code: 1, Err: "fixture comment failed"}
					warning = "WARN: blocked comment failed for o/r#1: fixture comment failed\n"
				}
				if kind == "gh-undecodable" {
					result.Err = string([]byte{255})
					warning = "WARN: blocker notification failed: UnicodeDecodeError\n"
					if service == "rejection" {
						warning = "WARN: rejection notification failed: UnicodeDecodeError\n"
					}
				}
				github.EXPECT().Run([]string{"issue", "comment", "1", "--repo", "o/r", "--body", blockedBody(reason, "~~~")}).Return(result).Once().NotBefore(previous)
				code, out, errout := runOwner(t, "engineer-result", args, d)
				if service == "result" {
					require.Zero(t, code)
					require.Equal(t, "{\"acknowledged\": true, \"payload_sha256\": \"digest\", \"replayed\": false, \"result_kind\": \"blocked\", \"submission_id\": \"accepted\"}\n", out)
					require.Equal(t, warning, errout)
				} else {
					require.Equal(t, 2, code)
					require.Empty(t, out)
					require.Equal(t, "Engineer report rejection durably recorded: status=blocked\n"+warning+"ERROR: Engineer result NOT recorded: base SHA does not match the Engineer assignment\n", errout)
				}
			})
		}
	}
}

func TestEngineerBlockedReplay(t *testing.T) {
	t.Run("commands-engineer-replay-blocked", func(t *testing.T) {
		db, d := ownerDB(t, false)
		d.GH = NewMockGitHub(t)
		d.Slack = NewMockSlack(t)
		db.EXPECT().SubmitEngineer(mock.Anything, true).Return(fixtureRow[store.EngineerAcknowledgment](t, pyjson.O("submission_id", "accepted", "payload_sha256", "digest", "result_kind", "blocked")), false, nil).Once()
		args := engineerArguments()
		args[13] = "blocked"
		args = append(args, "--summary", "Fixture blocker")
		code, out, errout := runOwner(t, "engineer-result", args, d)
		require.Zero(t, code)
		require.Empty(t, errout)
		// app.engineer_result.main: a replay acknowledges the same row without repeating notifications.
		require.Equal(t, "{\"acknowledged\": true, \"payload_sha256\": \"digest\", \"replayed\": true, \"result_kind\": \"blocked\", \"submission_id\": \"accepted\"}\n", out)
	})
}

func TestEngineerStaleRejection(t *testing.T) {
	db, d := ownerDB(t, false)
	d.GH = NewMockGitHub(t)
	d.Slack = NewMockSlack(t)
	db.EXPECT().SubmitEngineer(mock.Anything, true).Return(nil, false, store.EngineerRejected("stale engineer generation")).Once()
	db.EXPECT().BlockEngineerRejection("selected-run", engineerStep, engineerGeneration, "stale engineer generation").Return(nil, nil).Once()
	code, out, errout := runOwner(t, "engineer-result", engineerArguments(), d)
	require.Equal(t, 2, code)
	require.Empty(t, out)
	require.Equal(t, "ERROR: Engineer result NOT recorded: stale engineer generation\n", errout)
}
