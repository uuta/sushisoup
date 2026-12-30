package reviewservice

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
	"golang.org/x/sys/unix"
)

// Literal documents replace app.review_service.execute_review fixture outputs.
func executionDocument(manager bool) *pyjson.Object {
	d := pyjson.O("status", "clean", "must_fix", []any{}, "optional", []any{}, "verification", []any{}, "unverifiable_external", []any{}, "summary", "Review complete", "blocker_kind", nil)
	if manager {
		d.Set("protocol", "serial-manager-dispositions/v2")
		d.Set("triage_owner", "serial_manager")
		d.Set("dispositions", []any{})
	}
	return d
}
func executionFixture(t *testing.T) (*worker, *MockStore, *MockModel, *store.ReviewExecution, *pyjson.Object, string) {
	t.Helper()
	db := NewMockStore(t)
	model := NewMockModel(t)
	d, root := isolatedDependencies(t, db)
	d.Model = model
	dir := filepath.Join(root, "tmp/review-executions/job")
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app/provider_tips"), 0700))
	for _, provider := range []string{"codex", "claude"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, "app/provider_tips", provider+".txt"), nil, 0600))
	}
	setHead(t, d.Git, strings.Repeat("a", 40))
	request := pyjson.O("contract", "AC", "verification", "Local tests passed", "diff", "exact patch", "head_sha", strings.Repeat("a", 40), "lenses", []any{"requirements", "correctness", "security"}, "optional_lenses", pyjson.O(), "dropped_lenses", pyjson.O())
	job := &store.ReviewExecution{RunID: fixtureRunID, ExecutionID: "job", OwnerToken: pointer("owner"), Generation: 1, HeadSHA: strings.Repeat("a", 40), ArtifactRelativePath: "tmp/review-executions/job", DeadlineAt: store.ReviewTimestamp(time.Now().Add(time.Hour).Format(time.RFC3339Nano)), AttemptCount: 1, State: "running"}
	saveRequest(t, dir, job, request)
	return &worker{db: db, d: d, serviceCwd: root, tipsCheckout: root, errout: &bytes.Buffer{}}, db, model, job, request, dir
}
func setHead(t *testing.T, git, head string) {
	t.Helper()
	require.NoError(t, os.WriteFile(git, []byte("#!/bin/sh\ncase \"$3\" in diff) exit 0;; rev-parse) printf \""+head+"\\n\";; *) exit 9;; esac\n"), 0700))
}
func saveRequest(t *testing.T, dir string, job *store.ReviewExecution, request *pyjson.Object) {
	t.Helper()
	raw, err := encoded(request, pyjson.Canonical)
	require.NoError(t, err)
	job.RequestSHA256 = reviewprocess.Digest(raw)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "request.json"), raw, 0600))
}
func artifactDiff(t *testing.T, dir string, request *pyjson.Object) {
	t.Helper()
	raw := []byte(strings.Repeat("exact diff line\n", 20000))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "full.diff"), raw, 0600))
	summary := pyjson.O("text", "summary", "sha256", reviewprocess.Digest([]byte("summary")), "bytes", 7, "truncated", false)
	request.Set("reviewed_from_sha", request.Get("head_sha"))
	request.Set("diff", pyjson.O("kind", "review-diff-artifact/v1", "base_sha", request.Get("head_sha"), "head_sha", request.Get("head_sha"), "artifact_relative_path", "tmp/review-executions/job/full.diff", "sha256", reviewprocess.Digest(raw), "bytes", len(raw), "stat", summary, "name_status", summary))
}
func expectCalls(t *testing.T, db *MockStore, model *MockModel, job *store.ReviewExecution, calls []string, respond func(string, reviewprocess.Options) (any, error)) {
	t.Helper()
	attempt := job.AttemptCount
	for _, name := range calls {
		db.EXPECT().ReviewCallEvent("job", "owner", fmt.Sprintf("%s_policy_attempt_%d", name, attempt), mock.Anything).Return(nil).Once()
		db.EXPECT().ReviewEvent("job", "owner", name+"_started").Return(nil).Once()
		db.EXPECT().ReviewCallEvent("job", "owner", callCompletionKey(name, attempt), mock.MatchedBy(func(event store.ReviewCall) bool {
			return len(event.SHA256) == 64 && event.CompletedAt != ""
		})).Return(nil).Maybe()
	}
	model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
		name := filepath.Base(o.LogDir)
		name, _, _ = strings.Cut(name, "-attempt-")
		require.Equal(t, filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(o.LogDir)))), o.Worktree)
		require.NotNil(t, o.Cancelled)
		require.False(t, o.Cancelled())
		require.False(t, o.Deadline.IsZero())
		value := any(executionDocument(name == "manager"))
		var err error
		if respond != nil {
			value, err = respond(name, o)
		}
		if err == nil {
			err = o.Validate(value)
		}
		return value, err
	}).Times(len(calls))
}
func expectPublication(t *testing.T, w *worker, db *MockStore, job *store.ReviewExecution, stale bool, candidateIDs ...string) {
	t.Helper()
	tx := NewMockPublishTx(t)
	db.EXPECT().ReviewLockedRun(fixtureRunID, mock.Anything).RunAndReturn(func(_ string, fn func(PublishTx, *store.ReviewRunSnapshot) error) error {
		run := &store.ReviewRunSnapshot{RunID: fixtureRunID, Status: "reviewing", Metadata: store.ReviewRunMetadata{ExecutionID: pointer("job"), Generation: 1}}
		if stale {
			run.Status = "engineering"
		}
		return fn(tx, run)
	}).Once()
	tx.EXPECT().ExecutionForUpdate("job").Return(job, nil).Once()
	tx.EXPECT().PersistReviewResult(mock.MatchedBy(func(p store.ReviewPublication) bool {
		return p.ExecutionID == job.ExecutionID && deref(p.ResultSHA256) == deref(job.ResultSHA256)
	})).Run(func(p store.ReviewPublication) {
		if candidateIDs != nil {
			requireDispositionIDs(t, p.Document, candidateIDs...)
			require.Len(t, p.Candidates, len(candidateIDs))
			for i, id := range candidateIDs {
				require.Equal(t, id, p.Candidates[i].ID)
			}
		}
	}).Return(nil).Once()
	if stale {
		tx.EXPECT().PublishObsolete("job").Return(nil).Once()
	} else {
		tx.EXPECT().PublishComplete("job").Return(nil).Once()
	}
}

func requireDispositionIDs(t *testing.T, doc any, want ...string) {
	t.Helper()
	dispositions := array(object(doc).Get("dispositions"))
	require.Len(t, dispositions, len(want))
	for i, id := range want {
		require.Regexp(t, `^sha256:[0-9a-f]{64}$`, id)
		require.Equal(t, id, object(dispositions[i]).Get("candidate_id"))
	}
}

func requireSavedDispositionIDs(t *testing.T, dir string, want ...string) {
	t.Helper()
	for _, name := range []string{"manager.json", "result.json"} {
		doc, err := reviewprocess.ReadJSON(filepath.Join(dir, name))
		require.NoError(t, err)
		requireDispositionIDs(t, doc, want...)
	}
}

func promptCandidates(t *testing.T, prompt string) []any {
	t.Helper()
	_, tail, ok := strings.Cut(prompt, "\nMANAGER CANDIDATES:\n")
	require.True(t, ok)
	raw, _, ok := strings.Cut(tail, "\nLENS RESULTS:\n")
	require.True(t, ok)
	v, err := reviewprocess.DecodeJSON([]byte(raw))
	require.NoError(t, err)
	return array(v)
}

func TestReviewFullPaths(t *testing.T) {
	for _, name := range []string{"review-legacy-standard-clean", "review-candidate-standard-clean", "review-lightweight", "review-candidate-unicode", "review-follow-up", "review-oversized-diff", "review-retry-success"} {
		t.Run(name, func(t *testing.T) {
			w, db, model, job, request, dir := executionFixture(t)
			w.d.runtimeEnvFile = &runtimeenv.FileIdentity{Path: "/fixture/loaded-env"}
			calls := []string{"requirements", "correctness", "security", "manager"}
			if strings.Contains(name, "candidate") {
				profile, err := reviewprotocol.Specification(reviewprotocol.Standard)
				require.NoError(t, err)
				request.Set("review_profile", profile)
			}
			if name == "review-lightweight" {
				profile, err := reviewprotocol.Specification(reviewprotocol.Lightweight)
				require.NoError(t, err)
				request.Set("review_profile", profile)
				request.Set("lenses", []any{"combined"})
				calls = []string{"combined", "manager"}
			}
			if name == "review-oversized-diff" {
				artifactDiff(t, dir, request)
			}
			if name == "review-follow-up" {
				request.Set("review_mode", "follow_up")
				request.Set("prior_accepted_findings", []any{})
				request.Set("prior_verification_evidence", []any{"Prior test"})
				request.Set("prior_review_dispositions", []any{})
				request.Set("directly_affected_paths", []any{"file.go"})
			}
			if name == "review-candidate-unicode" {
				request.Set("contract", "日本語 AC")
			}
			if name == "review-retry-success" {
				job.AttemptCount = 2
				events := make(map[string]store.ReviewCall)
				for _, lens := range []string{"correctness", "security"} {
					raw, err := encoded(executionDocument(false), pyjson.Unicode)
					require.NoError(t, err)
					require.NoError(t, reviewprocess.AtomicWrite(filepath.Join(dir, lens+".json"), raw))
					events[callCompletionKey(lens, 1)] = store.ReviewCall{SHA256: reviewprocess.Digest(raw)}
				}
				job.Events.Calls = events
				calls = []string{"requirements", "manager"}
			}
			saveRequest(t, dir, job, request)
			if strings.Contains(name, "candidate") || name == "review-lightweight" {
				job.CandidateSubmissionID = pointer("submission")
				input := request.Copy()
				configuration := object(request.Get("review_profile"))
				input.Delete("review_profile")
				if len(configuration.Fields) > 0 {
					input.Set("profile_options", pyjson.O(text(configuration, "profile"), configuration))
				}
				raw, err := encoded(input, pyjson.Canonical)
				require.NoError(t, err)
				configurationRaw, err := encoded(configuration, pyjson.Canonical)
				require.NoError(t, err)
				var settings store.ReviewWorkflowConfiguration
				require.NoError(t, settings.UnmarshalJSON(configurationRaw))
				db.EXPECT().ReviewSelected(job.ExecutionID, job.CandidateSubmissionID).Return(&store.ReviewSelection{WorkflowIdentifier: "noninteractive", WorkflowVersion: "v1", Input: raw, InputSHA256: reviewprocess.Digest(raw), Configuration: settings}, nil).Once()
				require.NoError(t, os.Remove(filepath.Join(dir, "request.json")))
			}
			correctnessDone := make(chan struct{})
			var candidateIDs []string
			if name == "review-candidate-unicode" {
				candidateIDs = []string{"sha256:aa9860c9f41cb6ce4b15d6e75ce4b699fc48e1d834abe33a995656c190ad6b39"}
				db.EXPECT().ReviewCallEvent("job", "owner", callCompletionKey("correctness", 1), mock.Anything).Run(func(_, _, _ string, _ store.ReviewCall) { close(correctnessDone) }).Return(nil).Once()
			}
			expectCalls(t, db, model, job, calls, func(call string, o reviewprocess.Options) (any, error) {
				require.Same(t, w.d.runtimeEnvFile, o.RuntimeEnvFile)
				require.Contains(t, o.Prompt, "AC")
				require.Equal(t, 1, strings.Count(o.Prompt, ascii(pmprotocol.DefaultContract())), "every review call carries the default contract input")
				if name == "review-follow-up" {
					require.Contains(t, o.Prompt, "Prior test")
					require.Contains(t, o.Prompt, "file.go")
				}
				if name == "review-oversized-diff" {
					require.Contains(t, o.Prompt, "full.diff")
					require.NotContains(t, o.Prompt, strings.Repeat("exact diff line\n", 10))
				}
				if name == "review-candidate-unicode" {
					doc := executionDocument(call == "manager")
					if call == "requirements" || call == "correctness" {
						title := "STRASSE FILE i\u0307 σ"
						id := "req-1"
						severity := "high"
						if call == "requirements" {
							<-correctnessDone
						} else {
							title = "\x1cStraße ﬁle İ Σ\u3000"
							id = "correct-2"
							severity = "medium"
						}
						doc.Set("status", "fix_required")
						doc.Set("must_fix", []any{pyjson.O("id", id, "title", title, "description", "Concrete failure", "location", "content:1", "severity", severity, "evidence", "Observed", "contract", "AC")})
					}
					if call == "manager" {
						candidates := promptCandidates(t, o.Prompt)
						require.Len(t, candidates, 1)
						c := object(candidates[0])
						require.Equal(t, "C1", c.Get("candidate_id"))
						f := object(c.Get("finding"))
						require.Equal(t, "correct-2", f.Get("id"))
						require.True(t, pyjson.Equal([]any{"correctness", "requirements"}, c.Get("source_lenses")))
						doc.Set("status", "fix_required")
						doc.Set("must_fix", []any{f})
						doc.Set("dispositions", []any{pyjson.O("candidate_id", c.Get("candidate_id"), "source_lenses", c.Get("source_lenses"), "disposition", "accepted_must_fix", "reason", "Verified violation", "result_finding_index", 0)})
					}
					return doc, nil
				}
				return executionDocument(call == "manager"), nil
			})
			db.EXPECT().ReviewTransition("job", "owner", "running", "publishing", mock.Anything).RunAndReturn(func(_, _, _, _ string, f store.ReviewTransition) (*store.ReviewExecution, error) {
				require.Equal(t, "completed", *f.Outcome)
				require.Equal(t, "consume", *f.Next)
				require.NotEmpty(t, f.Artifacts.Manager)
				job.State = "publishing"
				job.ResultSHA256 = f.SHA
				job.Events.Artifacts = f.Artifacts
				return job, nil
			}).Once()
			expectPublication(t, w, db, job, false, candidateIDs...)
			require.NoError(t, w.execute("o/r", 1, w.serviceCwd, job))
			if name == "review-candidate-unicode" {
				requireSavedDispositionIDs(t, dir, candidateIDs...)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "result.json"))
			require.NoError(t, err)
			exported, err := os.ReadFile(filepath.Join(w.serviceCwd, "tmp/review-result.json"))
			require.NoError(t, err)
			require.Equal(t, raw, exported)
			require.Equal(t, reviewprocess.Digest(raw), deref(job.ResultSHA256))
			metrics, err := reviewprocess.ReadJSON(filepath.Join(dir, "metrics.json"))
			require.NoError(t, err)
			require.True(t, pyjson.Equal(len(calls), object(metrics).Get("model_call_count")))
			if name == "review-retry-success" {
				require.FileExists(t, filepath.Join(dir, "requirements.attempt-2.json"))
				require.FileExists(t, filepath.Join(dir, "manager.attempt-2.json"))
			}
		})
	}
}

func TestReviewExecutionFailures(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"head-changed", "request_or_head_changed"}, {"request-bytes-changed", "request_or_head_changed"}, {"request-missing", "FileNotFoundError"}, {"request-fifo", "OSError"}, {"request-oversized", "OSError"}, {"dirty-worktree", "CalledProcessError"}, {"invalid-request", "ValueError"}, {"invalid-json", "JSONDecodeError"}, {"invalid-utf8", "UnicodeDecodeError"}, {"missing-tips", "FileNotFoundError"},
	} {
		t.Run("review-failure-"+tc.name, func(t *testing.T) {
			w, db, _, job, request, dir := executionFixture(t)
			path := filepath.Join(dir, "request.json")
			switch tc.name {
			case "head-changed":
				job.HeadSHA = strings.Repeat("f", 40)
			case "request-bytes-changed":
				require.NoError(t, os.WriteFile(path, []byte("{}"), 0600))
			case "request-missing":
				require.NoError(t, os.Remove(path))
			case "request-fifo":
				require.NoError(t, os.Remove(path))
				require.NoError(t, unix.Mkfifo(path, 0600))
			case "request-oversized":
				require.NoError(t, os.Truncate(path, 1<<30))
			case "dirty-worktree":
				require.NoError(t, os.WriteFile(w.d.Git, []byte("#!/bin/sh\nexit 1\n"), 0700))
			case "invalid-request":
				request.Set("contract", "")
				saveRequest(t, dir, job, request)
			case "invalid-json", "invalid-utf8":
				raw := []byte("{")
				if tc.name == "invalid-utf8" {
					raw = []byte{255}
				}
				job.RequestSHA256 = reviewprocess.Digest(raw)
				require.NoError(t, os.WriteFile(path, raw, 0600))
			case "missing-tips":
				require.NoError(t, os.Remove(filepath.Join(w.serviceCwd, "app/provider_tips/codex.txt")))
			}
			state, outcome, next := "failed", "verification_required", "verify"
			if tc.code == "request_or_head_changed" {
				state, outcome, next = "obsolete", "stale", "obsolete"
			}
			db.EXPECT().ReviewTransition("job", "owner", "running", state, mock.MatchedBy(func(f store.ReviewTransition) bool {
				return *f.Code == tc.code && *f.Outcome == outcome && *f.Next == next
			})).Return(nil, nil).Once()
			require.Equal(t, tc.code, errorCode(w.execute("o/r", 1, w.serviceCwd, job)))
			require.NoFileExists(t, filepath.Join(dir, "result.json"))
		})
	}
}
func TestReviewSelectionInput(t *testing.T) {
	for _, name := range []string{"missing", "undispatched", "conflict"} {
		t.Run("review-selection-"+name, func(t *testing.T) {
			w, db, _, job, request, dir := executionFixture(t)
			job.CandidateSubmissionID = pointer("submission")
			var selected *store.ReviewSelection
			if name == "conflict" {
				raw, err := encoded(request, pyjson.Canonical)
				require.NoError(t, err)
				selected = &store.ReviewSelection{WorkflowIdentifier: "noninteractive", WorkflowVersion: "v1", Input: raw, InputSHA256: reviewprocess.Digest(raw)}
				require.NoError(t, os.WriteFile(filepath.Join(dir, "request.json"), []byte("conflict"), 0600))
			}
			db.EXPECT().ReviewSelected(job.ExecutionID, job.CandidateSubmissionID).Return(selected, nil).Once()
			code := "ValueError"
			if name == "conflict" {
				code = "RuntimeError"
			}
			db.EXPECT().ReviewTransition("job", "owner", "running", "failed", mock.MatchedBy(func(f store.ReviewTransition) bool { return *f.Code == code && *f.Outcome == "verification_required" })).Return(nil, nil).Once()
			require.Equal(t, code, errorCode(w.execute("o/r", 1, w.serviceCwd, job)))
		})
	}
}
func TestReviewArtifactPathRestart(t *testing.T) {
	w, _, _, job, _, _ := executionFixture(t)
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.Rename(filepath.Join(w.serviceCwd, "tmp"), outside))
	require.NoError(t, os.Symlink(outside, filepath.Join(w.serviceCwd, "tmp")))
	// app.review_service.execute_review checks containment before its failure handler.
	require.Error(t, w.execute("o/r", 1, w.serviceCwd, job))
	// No transition: the next worker owns recovery (TestReviewRecover).
}

// Outcomes replace app.review_service.execute_review failure classification.
func TestReviewModelFailureClassification(t *testing.T) {
	for _, code := range []string{"malformed_stream", "nonzero_exit", "provider_failure", "missing_or_duplicate_terminal", "truncated_stream", "deadline_exceeded", "event_limit_exceeded", "output_limit_exceeded", "descendants_remaining", "cancelled", "process_cleanup_uncertain", "invalid_final_result", "KeyError"} {
		t.Run(code, func(t *testing.T) {
			w, db, model, job, request, dir := executionFixture(t)
			profile, err := reviewprotocol.Specification(reviewprotocol.Lightweight)
			require.NoError(t, err)
			request.Set("review_profile", profile)
			request.Set("lenses", []any{"combined"})
			saveRequest(t, dir, job, request)
			db.EXPECT().ReviewCallEvent("job", "owner", "combined_policy_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewCallEvent("job", "owner", "combined_failure_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewCallEvent("job", "owner", "failed_call", mock.MatchedBy(func(i store.ReviewCall) bool {
				return i.Call == "combined" && i.Role == "review.lightweight.combined"
			})).Return(nil).Once()
			db.EXPECT().ReviewEvent("job", "owner", "combined_started").Return(nil).Once()
			model.EXPECT().Run(mock.Anything).Return(nil, &reviewprotocol.Error{Class: "ReviewExecutionError", Code: code, Uncertain: code == "process_cleanup_uncertain"}).Once()
			if member(code, "malformed_stream", "nonzero_exit", "provider_failure", "missing_or_duplicate_terminal", "truncated_stream") {
				db.EXPECT().ReviewRetry(fixtureRunID, "job", "owner", code, job.HeadSHA, job.RequestSHA256).Return(&store.ReviewExecution{RunID: fixtureRunID, State: "queued"}, "", nil).Once()
			} else {
				state, outcome, next := "failed", "verification_required", "verify"
				if code == "process_cleanup_uncertain" {
					state, outcome, next = "uncertain", "uncertain_writer", "inspect_writer"
				}
				db.EXPECT().ReviewTransition("job", "owner", "running", state, mock.MatchedBy(func(f store.ReviewTransition) bool {
					return *f.Code == code && *f.Outcome == outcome && *f.Next == next
				})).Return(nil, nil).Once()
			}
			require.Equal(t, code, errorCode(w.execute("o/r", 1, w.serviceCwd, job)))
		})
	}
}

func TestReviewOptionalFlows(t *testing.T) {
	for _, name := range []string{"floor-no-finding", "floor-finding", "contract", "routing", "routing-invalid", "cap", "claude"} {
		t.Run("review-optional-"+name, func(t *testing.T) {
			w, db, model, job, request, dir := executionFixture(t)
			calls := []string{"requirements", "correctness", "security", "manager"}
			gates := pyjson.O()
			lenses := array(request.Get("lenses"))
			add := func(lens, criterion string) {
				lenses = append(lenses, lens)
				gates.Set(lens, pyjson.O("criterion", criterion, "evidence", "Concrete fixture evidence"))
			}
			switch name {
			case "floor-no-finding", "floor-finding":
				add("resilience", "floor_confirmation")
				if name == "floor-finding" {
					calls = append(calls, "resilience")
				}
			case "contract":
				add("reuse", "contract_evidence")
				calls = append(calls, "reuse")
			case "routing", "routing-invalid":
				add("concurrency", "manager_high_risk")
				add("resilience", "manager_high_risk")
				calls = append(calls, "manager-routing")
				if name == "routing" {
					calls = append(calls, "concurrency")
				} else {
					calls = calls[:3]
					calls = append(calls, "manager-routing")
				}
			case "cap":
				for _, lens := range []string{"reuse", "concurrency", "resilience"} {
					add(lens, "contract_evidence")
				}
				calls = append(calls, "reuse", "concurrency")
			case "claude":
				profile, err := reviewprotocol.Specification(reviewprotocol.Standard)
				require.NoError(t, err)
				object(profile.Get("lenses")).Set("requirements", []any{"claude", "claude-opus-5-5", "low"})
				profile.Set("manager", []any{"claude", "claude-opus-5-5", "medium"})
				request.Set("review_profile", profile)
			}
			request.Set("lenses", lenses)
			request.Set("optional_lenses", gates)
			saveRequest(t, dir, job, request)
			finding := pyjson.O("id", "f1", "title", "Defect", "description", "Broken", "location", "file:1", "severity", "high", "evidence", "Observed", "contract", "AC")
			var candidateIDs []string
			if name == "floor-finding" {
				id, err := reviewprotocol.FindingCandidateID(finding)
				require.NoError(t, err)
				candidateIDs = []string{id}
			}
			expectCalls(t, db, model, job, calls, func(call string, o reviewprocess.Options) (any, error) {
				if name == "claude" && (call == "requirements" || call == "manager") {
					require.Equal(t, "claude", o.Engine)
				}
				if call == "concurrency" && name == "routing" {
					require.Contains(t, strings.Join(o.Argv, " "), "medium")
				}
				if call == "manager-routing" {
					if name == "routing-invalid" {
						invalid := pyjson.O("decisions", []any{})
						// Exercise the service validator before reproducing the adapter's error normalization.
						require.EqualError(t, o.Validate(invalid), "optional routing must decide every manager_high_risk candidate exactly once")
						return invalid, executionError(reviewprotocol.CodeInvalidFinalResult)
					}
					return pyjson.O("decisions", []any{pyjson.O("lens", "concurrency", "launch", true, "reason", "Concrete race"), pyjson.O("lens", "resilience", "launch", false, "reason", "Floor covered")}), nil
				}
				doc := executionDocument(call == "manager")
				if name == "floor-finding" && call == "requirements" {
					doc.Set("status", "fix_required")
					doc.Set("must_fix", []any{finding})
				}
				if name == "floor-finding" && call == "manager" {
					doc.Set("status", "fix_required")
					doc.Set("must_fix", []any{finding})
					doc.Set("dispositions", []any{pyjson.O("candidate_id", "C1", "source_lenses", []any{"requirements"}, "disposition", "accepted_must_fix", "reason", "Contract violation", "result_finding_index", 0)})
				}
				return doc, nil
			})
			if name == "routing-invalid" {
				for _, key := range []string{"manager-routing_failure_attempt_1", "failed_call"} {
					db.EXPECT().ReviewCallEvent("job", "owner", key, mock.Anything).Return(nil).Once()
				}
				db.EXPECT().ReviewTransition("job", "owner", "running", "failed", mock.MatchedBy(func(f store.ReviewTransition) bool { return *f.Code == "invalid_final_result" })).Return(nil, nil).Once()
				require.Equal(t, "invalid_final_result", errorCode(w.execute("o/r", 1, w.serviceCwd, job)))
				return
			}
			db.EXPECT().ReviewTransition("job", "owner", "running", "publishing", mock.Anything).RunAndReturn(func(_, _, _, _ string, f store.ReviewTransition) (*store.ReviewExecution, error) {
				job.State = "publishing"
				job.ResultSHA256 = f.SHA
				job.Events.Artifacts = f.Artifacts
				return job, nil
			}).Once()
			skipped := name == "floor-no-finding" || name == "routing" || name == "cap"
			if skipped {
				db.EXPECT().ReviewTransition("job", "owner", "publishing", "failed", mock.MatchedBy(func(f store.ReviewTransition) bool { return *f.Code == "saved_result_invalid" })).Return(&store.ReviewExecution{RunID: fixtureRunID, State: "failed"}, nil).Once()
			}
			if !skipped {
				expectPublication(t, w, db, job, false, candidateIDs...)
			}
			require.NoError(t, w.execute("o/r", 1, w.serviceCwd, job))
			if name == "floor-finding" {
				requireSavedDispositionIDs(t, dir, candidateIDs...)
			}
			decisions, err := reviewprocess.ReadJSON(filepath.Join(dir, "optional-lens-decisions.json"))
			require.NoError(t, err)
			for _, field := range object(decisions).Fields {
				launched := object(field.Value).Get("launched")
				if launched == true {
					require.FileExists(t, filepath.Join(dir, field.Key+".json"))
				} else {
					require.NoFileExists(t, filepath.Join(dir, field.Key+".json"))
				}
			}
		})
	}
}
func TestReviewCallEventsAndTips(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run("review-tool-events-"+engine, func(t *testing.T) {
			e, db, model := lensExecution(t)
			name := "requirements"
			require.NoError(t, os.WriteFile(filepath.Join(e.w.serviceCwd, "app/provider_tips", engine+".txt"), []byte("first tip\n"), 0600))
			for _, suffix := range []string{"started", "first_event", "tool_started", "tool_finished"} {
				db.EXPECT().ReviewEvent("job", "old-owner", name+"_"+suffix).Return(nil).Twice()
			}
			db.EXPECT().ReviewCallEvent("job", "old-owner", "requirements_policy_attempt_1", mock.Anything).Return(nil).Twice()
			db.EXPECT().ReviewCallEvent("job", "old-owner", callCompletionKey(name, 1), mock.Anything).Return(nil).Twice()
			index := 0
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				tip := "first tip"
				if index == 1 {
					tip = "reloaded tip"
				}
				require.True(t, strings.HasSuffix(o.Prompt, "\n\n"+tip+"\n"))
				index++
				for _, kind := range []string{"started", "completed"} {
					event := pyjson.O("type", "item."+kind, "item", pyjson.O("type", "command_execution"))
					if engine == "claude" {
						part := "tool_use"
						if kind == "completed" {
							part = "tool_result"
						}
						event = pyjson.O("type", "assistant", "message", pyjson.O("content", []any{pyjson.O("type", part)}))
					}
					require.NoError(t, o.OnEvent(event))
				}
				return executionDocument(false), nil
			}).Twice()
			schema := filepath.Join(e.directory, "schema.json")
			require.NoError(t, os.WriteFile(schema, []byte("{}"), 0600))
			for range 2 {
				_, err := e.call(name, []any{engine, "model", "low"}, "prompt", "floor", schema, lensValidator)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(e.w.serviceCwd, "app/provider_tips", engine+".txt"), []byte("reloaded tip\n"), 0600))
			}
		})
	}
}

func TestReviewManagerArtifacts(t *testing.T) {
	for _, name := range []string{"review-invalid-lens", "review-invalid-manager", "review-invalid-manager-key", "review-manager-external-resolution", "review-manager-verification-resolution", "unknown-alias", "raw-hash", "omitted-candidate", "missing-candidate-id", "repeated-alias"} {
		t.Run(name, func(t *testing.T) {
			e, db, model := lensExecution(t)
			call := "manager"
			if name == "review-invalid-lens" {
				call = "requirements"
			}
			doc := executionDocument(true)
			lenses := pyjson.O()
			candidates := []any{}
			canonicalIDs := map[string]string{}
			expected := ""
			message := ""
			wantStatus := "clean"
			switch name {
			case "review-invalid-lens":
				doc.Set("status", "nonsense")
				expected = "ReviewResultError"
			case "review-invalid-manager":
				doc.Set("triage_owner", "not-manager")
				expected = "ValueError"
			case "review-invalid-manager-key":
				doc.Delete("must_fix")
				expected = "KeyError"
			case "review-manager-external-resolution":
				doc.Set("status", "blocked")
				doc.Set("blocker_kind", "verification")
				doc.Set("verification", []any{"PR CI test results"})
			default:
				finding := pyjson.O("id", "f1", "title", "Defect", "description", "Broken", "location", "file:1", "severity", "high", "evidence", "Observed", "contract", "AC")
				other := finding.Copy()
				other.Set("title", "Another defect")
				for i, f := range []*pyjson.Object{finding, other} {
					id, err := reviewprotocol.FindingCandidateID(f)
					require.NoError(t, err)
					alias := fmt.Sprintf("C%d", i+1)
					canonicalIDs[alias] = id
					candidates = append(candidates, pyjson.O("candidate_id", id, "source_lenses", []any{"requirements"}, "finding", f))
					kind := "accepted_must_fix"
					var index any = 0
					if i == 1 {
						kind = "escalated"
						index = nil
					}
					doc.Set("dispositions", append(array(doc.Get("dispositions")), pyjson.O("candidate_id", alias, "source_lenses", []any{"requirements"}, "disposition", kind, "reason", "Concrete violation", "result_finding_index", index)))
				}
				dispositions := array(doc.Get("dispositions"))
				slices.Reverse(dispositions)
				first := object(dispositions[0])
				switch name {
				case "unknown-alias":
					first.Set("candidate_id", "C3")
					message = "manager dispositions contain an unknown candidate"
				case "raw-hash":
					first.Set("candidate_id", canonicalIDs["C2"])
					message = "manager dispositions contain an unknown candidate"
				case "omitted-candidate":
					doc.Set("dispositions", dispositions[1:])
					message = "manager dispositions must cover every candidate exactly once"
				case "missing-candidate-id":
					first.Delete("candidate_id")
					message = "invalid manager disposition shape"
				case "repeated-alias":
					first.Set("candidate_id", "C1")
					message = "manager dispositions contain a duplicate candidate"
				}
				if message != "" {
					expected = "ValueError"
				}
				doc.Set("status", "blocked")
				doc.Set("blocker_kind", "verification")
				doc.Set("must_fix", []any{finding})
				doc.Set("verification", []any{"Run local tests"})
				wantStatus = "fix_required"
			}
			validate := lensValidator
			if call == "manager" {
				validate = managerValidator(lenses, candidates, canonicalIDs)
			}
			db.EXPECT().ReviewCallEvent("job", "old-owner", call+"_policy_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewEvent("job", "old-owner", call+"_started").Return(nil).Once()
			if expected != "" {
				db.EXPECT().ReviewCallEvent("job", "old-owner", call+"_failure_attempt_1", mock.Anything).Return(nil).Once()
			} else {
				db.EXPECT().ReviewCallEvent("job", "old-owner", callCompletionKey(call, 1), mock.Anything).Return(nil).Once()
			}
			input := ascii(doc)
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				if call != "manager" {
					return nil, o.Validate(doc)
				}
				validationErr := o.Validate(doc)
				switch {
				case expected == "":
					require.NoError(t, validationErr)
				case message != "":
					require.EqualError(t, validationErr, message)
				default:
					require.Equal(t, expected, errorCode(validationErr))
				}
				return doc, nil
			}).Once()
			got, err := e.call(call, []any{"codex", "gpt-6.1-sol", "low"}, "prompt", "manager", "schema.json", validate)
			require.Equal(t, input, ascii(doc))
			if expected != "" {
				require.Equal(t, expected, errorCode(err))
				if message != "" {
					require.EqualError(t, err, message)
				}
				require.NoFileExists(t, filepath.Join(e.directory, "manager.json"))
				return
			}
			require.NoError(t, err)
			require.Equal(t, wantStatus, object(got).Get("status"))
			require.Nil(t, object(got).Get("blocker_kind"))
			saved, err := reviewprocess.ReadJSON(filepath.Join(e.directory, "manager.json"))
			require.NoError(t, err)
			require.True(t, pyjson.Equal(got, saved))
			if name == "review-manager-external-resolution" {
				require.True(t, pyjson.Equal([]any{"PR CI test results"}, object(saved).Get("unverifiable_external")))
			} else {
				require.Contains(t, ascii(object(saved).Get("verification")), "local")
				requireDispositionIDs(t, saved, canonicalIDs["C2"], canonicalIDs["C1"])
			}
		})
	}
}

func TestReviewStopModel(t *testing.T) {
	for _, name := range []string{"before-model", "lens", "manager"} {
		t.Run(name, func(t *testing.T) {
			e, db, model := lensExecution(t)
			call := "requirements"
			if name == "manager" {
				call = "manager"
			}
			db.EXPECT().ReviewCallEvent("job", "old-owner", call+"_policy_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewEvent("job", "old-owner", call+"_started").Return(nil).Once()
			db.EXPECT().ReviewCallEvent("job", "old-owner", call+"_failure_attempt_1", mock.Anything).Return(nil).Once()
			if name == "before-model" {
				e.w.stop.Store(true)
			}
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				if name != "before-model" {
					require.False(t, o.Cancelled())
					e.w.stop.Store(true)
				}
				require.True(t, o.Cancelled())
				return nil, executionError(reviewprotocol.CodeCancelled)
			}).Once()
			_, err := e.call(call, []any{"codex", "gpt-6.1-sol", "low"}, "prompt", "floor", "schema.json", lensValidator)
			require.Equal(t, "cancelled", errorCode(err))
			require.NoFileExists(t, filepath.Join(e.directory, call+".json"))
		})
	}
}

func TestManagerFormatRetry(t *testing.T) {
	malformedIDs := map[string]string{"numeric-candidate-id": "7", "null-candidate-id": "null"}
	for _, scenario := range []string{"success", "numeric-candidate-id", "null-candidate-id", "decode-failure", "invalid-again", "deadline-too-close", "already-retried", "head-changed", "request-changed", "generation-changed"} {
		t.Run(scenario, func(t *testing.T) {
			w, db, model, job, _, dir := executionFixture(t)
			if scenario == "deadline-too-close" {
				job.DeadlineAt = store.ReviewTimestamp(time.Now().Add(time.Second).Format(time.RFC3339Nano))
			}
			if scenario == "already-retried" {
				job.AttemptCount = 2
				job.Events.ManagerFormatRetried = true
			}
			if scenario != "already-retried" {
				generation := 1
				if scenario == "generation-changed" {
					generation = 2
				}
				db.EXPECT().ReviewRunSnapshot(fixtureRunID).Return(&store.ReviewRunSnapshot{RunID: fixtureRunID, Status: "reviewing", Metadata: store.ReviewRunMetadata{ExecutionID: pointer("job"), Generation: int64(generation)}}, nil).Once()
			}
			attempt := job.AttemptCount
			rawID, malformed := malformedIDs[scenario]
			succeeds := malformed || scenario == "success" || scenario == "decode-failure"
			retries := succeeds || scenario == "invalid-again"
			calls := []string{"requirements", "correctness", "security", "manager"}
			if retries {
				calls = append(calls, "manager-format-retry")
				db.EXPECT().ReviewCallEvent("job", "owner", "manager_format_retry", mock.MatchedBy(func(v store.ReviewCall) bool {
					return v.ErrorCode == "invalid_final_result"
				})).Return(nil).Once()
			}
			failureNames := []string{"manager"}
			if scenario == "invalid-again" {
				failureNames = append(failureNames, "manager-format-retry")
			}
			for _, name := range failureNames {
				db.EXPECT().ReviewCallEvent("job", "owner", fmt.Sprintf("%s_failure_attempt_%d", name, attempt), mock.MatchedBy(func(v store.ReviewCall) bool {
					return v.ErrorCode == "invalid_final_result" && v.Role == "review.standard.manager"
				})).Return(nil).Once()
			}
			var first reviewprocess.Options
			managerCalls := 0
			var invalidID any = "C9"
			diagnostic := "manager dispositions contain an unknown candidate"
			switch {
			case malformed:
				value, err := reviewprocess.DecodeJSON([]byte(rawID))
				require.NoError(t, err)
				invalidID = value
				diagnostic = "manager disposition candidate_id must be a short ID such as C1"
			case scenario == "decode-failure":
				diagnostic = "invalid_final_result"
			}
			finding := pyjson.O("id", "f1", "title", "Defect", "description", "Broken", "location", "file:1", "severity", "high", "evidence", "Observed", "contract", "AC")
			expectCalls(t, db, model, job, calls, func(name string, o reviewprocess.Options) (any, error) {
				if name != "manager" && name != "manager-format-retry" {
					doc := executionDocument(false)
					if name == "requirements" {
						doc.Set("optional", []any{finding})
					}
					return doc, nil
				}
				managerCalls++
				outcome := "failed"
				if succeeds && managerCalls == 2 {
					outcome = "completed"
				}
				db.EXPECT().RecordModelCallUsage(mock.MatchedBy(func(u store.ModelCallUsage) bool {
					return u.ExecutionID == "job" && u.CallName == name && u.Attempt == attempt && u.Outcome == outcome && u.Engine == "codex" && u.Model == "gpt-6.1-sol" && u.Effort == "low" && u.InputFresh == 40
				})).Return(nil).Once()
				o.OnUsage(reviewprocess.Usage{InputFresh: 40})
				doc := executionDocument(true)
				disposition := pyjson.O("candidate_id", invalidID, "source_lenses", []any{"requirements"}, "disposition", "rejected", "reason", "Insufficient evidence", "result_finding_index", nil)
				doc.Set("dispositions", []any{disposition})
				if managerCalls == 1 {
					first = o
					// Provider tips must not change the retry's prepared input.
					require.NoError(t, os.WriteFile(filepath.Join(w.serviceCwd, "app/provider_tips/codex.txt"), []byte("changed tip"), 0600))
				} else {
					require.Equal(t, first.Prompt+"\nPrevious manager response failed validation: "+fmt.Sprintf("%q", diagnostic), o.Prompt)
					require.Equal(t, first.Argv, o.Argv)
					require.Equal(t, first.Deadline, o.Deadline)
					require.Equal(t, first.Worktree, o.Worktree)
					require.NotEqual(t, first.LogDir, o.LogDir)
					if succeeds {
						disposition.Set("candidate_id", "C1")
						return doc, nil
					}
				}
				if scenario == "head-changed" {
					setHead(t, w.d.Git, strings.Repeat("f", 40))
				}
				if scenario == "request-changed" {
					require.NoError(t, os.WriteFile(filepath.Join(dir, "request.json"), []byte("changed"), 0600))
				}
				switch {
				case managerCalls == 2:
					disposition.Delete("candidate_id")
					require.EqualError(t, o.Validate(doc), "invalid manager disposition shape")
				case scenario != "decode-failure":
					require.EqualError(t, o.Validate(doc), diagnostic)
				}
				return nil, &reviewprotocol.Error{Class: "ReviewExecutionError", Code: "invalid_final_result", MustFixDetails: fmt.Sprintf("must-fix from call %d", managerCalls)}
			})
			if succeeds {
				db.EXPECT().ReviewTransition("job", "owner", "running", "publishing", mock.Anything).RunAndReturn(func(_, _, _, _ string, f store.ReviewTransition) (*store.ReviewExecution, error) {
					job.State = "publishing"
					job.ResultSHA256 = f.SHA
					job.Events.Artifacts = f.Artifacts
					return job, nil
				}).Once()
				id, err := reviewprotocol.FindingCandidateID(finding)
				require.NoError(t, err)
				expectPublication(t, w, db, job, false, id)
				require.NoError(t, w.execute("o/r", 1, w.serviceCwd, job))
				requireSavedDispositionIDs(t, dir, id)
			} else {
				wantCode, state := "invalid_final_result", "failed"
				if scenario == "head-changed" || scenario == "request-changed" || scenario == "generation-changed" {
					wantCode, state = "request_or_head_changed", "obsolete"
				}
				db.EXPECT().ReviewCallEvent("job", "owner", "failed_call", mock.Anything).Return(nil).Maybe()
				db.EXPECT().ReviewTransition("job", "owner", "running", state, mock.MatchedBy(func(f store.ReviewTransition) bool {
					if *f.Code != wantCode {
						return false
					}
					if wantCode == "invalid_final_result" {
						wantCall := 1
						if retries {
							wantCall = 2
						}
						return f.Details != nil && *f.Details == fmt.Sprintf("must-fix from call %d", wantCall)
					}
					return true
				})).Return(nil, nil).Once()
				require.Equal(t, wantCode, errorCode(w.execute("o/r", 1, w.serviceCwd, job)))
				require.NoFileExists(t, filepath.Join(dir, "manager.json"))
			}
			wantCalls := 1
			if retries {
				wantCalls = 2
			}
			require.Equal(t, wantCalls, managerCalls)
			// Exact call expectations ensure each lens ran once and no third manager ran.
		})
	}
}

func TestManagerOtherFailuresDoNotFormatRetry(t *testing.T) {
	for _, code := range []string{"provider_failure", "nonzero_exit", "deadline_exceeded", "cancelled", "process_cleanup_uncertain"} {
		t.Run(code, func(t *testing.T) {
			e, db, model := lensExecution(t)
			db.EXPECT().ReviewCallEvent("job", "old-owner", "manager_policy_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewCallEvent("job", "old-owner", "manager_failure_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewEvent("job", "old-owner", "manager_started").Return(nil).Once()
			model.EXPECT().Run(mock.Anything).Return(nil, executionError(reviewprotocol.Code(code))).Once()
			_, err := e.call("manager", []any{"codex", "model", "low"}, "prompt", "manager", "schema.json", lensValidator)
			require.Equal(t, code, errorCode(err))
		})
	}
}

func TestReviewOpencodeSchemaAtModelBoundary(t *testing.T) {
	testReviewSchemaAtModelBoundary(t, "opencode", "anthropic/model")
}

func TestReviewSakanaSchemaAtModelBoundary(t *testing.T) {
	testReviewSchemaAtModelBoundary(t, "sakana", "fugu-max")
}

func TestReviewCodexSchemaAtModelBoundary(t *testing.T) {
	testReviewSchemaAtModelBoundary(t, "codex", "gpt-6.1-sol")
}

func testReviewSchemaAtModelBoundary(t *testing.T, engine, slug string) {
	t.Helper()
	w, db, model, job, request, dir := executionFixture(t)
	home := t.TempDir()
	env, err := runtimeenv.Resolve(func() (string, error) { return w.serviceCwd, nil },
		[]string{"HOME=owner", runtimeenv.FileKey + "="}, func() (string, error) { return home, nil })
	require.NoError(t, err)
	w.d.sakanaHome = env.SakanaHome
	require.NoError(t, os.WriteFile(filepath.Join(w.serviceCwd, "app/provider_tips", engine+".txt"), nil, 0600))
	profile, err := reviewprotocol.Specification(reviewprotocol.Standard)
	require.NoError(t, err)
	effort := "high"
	if engine == "codex" {
		effort = "low"
	}
	policy := []any{engine, slug, effort}
	object(profile.Get("lenses")).Set("requirements", policy)
	profile.Set("manager", policy)
	request.Set("review_profile", profile)
	saveRequest(t, dir, job, request)

	first := pyjson.O("id", "f1", "title", "Defect", "description", "Broken", "location", "file:1", "severity", "high", "evidence", "Observed", "contract", "AC")
	second := first.Copy()
	second.Set("id", "f2")
	second.Set("title", "Another defect")
	findings := []any{first, second}
	var canonicalIDs []string
	for _, f := range findings {
		id, err := reviewprotocol.FindingCandidateID(f)
		require.NoError(t, err)
		canonicalIDs = append(canonicalIDs, id)
	}
	expectCalls(t, db, model, job, []string{"requirements", "correctness", "security", "manager"}, func(name string, o reviewprocess.Options) (any, error) {
		doc := executionDocument(name == "manager")
		if name != "manager" && name != "requirements" {
			return doc, nil
		}

		require.Equal(t, engine, o.Engine)
		resolved, err := o.SakanaHome()
		require.NoError(t, err)
		require.Equal(t, filepath.Join(home, "owner"), resolved)
		schemaPath := filepath.Join(dir, "schema.json")
		if name == "manager" {
			schemaPath = filepath.Join(dir, "manager-schema.json")
		}
		var raw []byte
		if engine == "codex" {
			flag := slices.Index(o.Argv, "--output-schema")
			require.GreaterOrEqual(t, flag, 0)
			require.Equal(t, schemaPath, o.Argv[flag+1])
			raw, err = os.ReadFile(o.Argv[flag+1])
			require.NoError(t, err)
		} else {
			_, schema, ok := strings.Cut(o.Prompt, "Return only JSON matching this schema:\n")
			require.True(t, ok)
			require.Contains(t, o.Prompt, "git status")
			raw = []byte(schema)
		}
		if name == "requirements" {
			require.JSONEq(t, asset("review_schema.json"), string(raw))
			doc.Set("optional", findings)
			return doc, nil
		}

		candidates := promptCandidates(t, o.Prompt)
		require.Len(t, candidates, len(findings))
		schema, err := reviewprocess.DecodeJSON(raw)
		require.NoError(t, err)
		dispositions := object(object(object(schema).Get("properties")).Get("dispositions"))
		properties := object(object(dispositions.Get("items")).Get("properties"))
		rule, err := regexp.Compile(text(object(properties.Get("candidate_id")), "pattern"))
		require.NoError(t, err)
		answers := make([]any, len(candidates))
		for i, value := range candidates {
			c := object(value)
			alias := fmt.Sprintf("C%d", i+1)
			require.Equal(t, alias, c.Get("candidate_id"))
			require.True(t, pyjson.Equal(findings[i], c.Get("finding")))
			require.Equal(t, []any{"requirements"}, c.Get("source_lenses"))
			require.True(t, rule.MatchString(alias))
			require.False(t, rule.MatchString(canonicalIDs[i]))
			require.NotContains(t, o.Prompt, canonicalIDs[i])
			answers[i] = pyjson.O("candidate_id", alias, "source_lenses", c.Get("source_lenses"), "disposition", "rejected", "reason", "Insufficient evidence", "result_finding_index", nil)
		}
		doc.Set("dispositions", answers)
		return doc, nil
	})
	db.EXPECT().ReviewTransition("job", "owner", "running", "publishing", mock.Anything).RunAndReturn(func(_, _, _, _ string, f store.ReviewTransition) (*store.ReviewExecution, error) {
		job.State = "publishing"
		job.ResultSHA256 = f.SHA
		job.Events.Artifacts = f.Artifacts
		return job, nil
	}).Once()
	expectPublication(t, w, db, job, false, canonicalIDs...)
	require.NoError(t, w.execute("o/r", 1, w.serviceCwd, job))
}

func TestReviewModelOutsideCheckout(t *testing.T) {
	e, db, model := lensExecution(t)
	worktree := e.worktree
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	e.w.serviceCwd, e.w.tipsCheckout = cwd, ""
	schema := filepath.Join(e.directory, "schema.json")
	require.NoError(t, os.WriteFile(schema, []byte("{}"), 0600))
	db.EXPECT().ReviewCallEvent("job", "old-owner", "requirements_policy_attempt_1", mock.Anything).Return(nil).Once()
	db.EXPECT().ReviewEvent("job", "old-owner", "requirements_started").Return(nil).Once()
	db.EXPECT().ReviewCallEvent("job", "old-owner", callCompletionKey("requirements", 1), mock.Anything).Return(nil).Once()
	model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
		require.Equal(t, cwd, o.ServiceDir)
		require.Equal(t, worktree, o.Worktree)
		require.Contains(t, o.Prompt, "For an interactive Engineer assignment, use the normal shell")
		return executionDocument(false), nil
	}).Once()
	_, err = e.call("requirements", []any{"opencode", "model", "low"}, "prompt", "floor", schema, lensValidator)
	require.NoError(t, err)
}

func TestSupervisedDiagnosticTimeoutPreservesUncertainWriter(t *testing.T) {
	w, db, model, job, request, dir := executionFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w.d.commandContext = ctx
	profile, err := reviewprotocol.Specification(reviewprotocol.Lightweight)
	require.NoError(t, err)
	request.Set("review_profile", profile)
	request.Set("lenses", []any{"combined"})
	saveRequest(t, dir, job, request)
	timeout := &pgconn.PgError{Code: "57014"}
	db.EXPECT().ReviewCallEvent("job", "owner", "combined_policy_attempt_1", mock.Anything).Return(nil).Once()
	db.EXPECT().ReviewEvent("job", "owner", "combined_started").Return(nil).Once()
	model.EXPECT().Run(mock.Anything).RunAndReturn(func(reviewprocess.Options) (any, error) {
		cancel()
		return nil, executionError(reviewprotocol.CodeProcessCleanupUncertain)
	}).Once()
	db.EXPECT().ReviewCallEvent("job", "owner", "combined_failure_attempt_1", mock.Anything).Return(timeout).Once()
	db.EXPECT().ReviewCallEvent("job", "owner", "failed_call", mock.MatchedBy(func(event store.ReviewCall) bool {
		return event.ErrorCode == "process_cleanup_uncertain"
	})).Return(timeout).Once()
	db.EXPECT().ReviewTransition("job", "owner", "running", "uncertain", mock.MatchedBy(func(f store.ReviewTransition) bool {
		return *f.Code == "process_cleanup_uncertain" && *f.Outcome == "uncertain_writer" && *f.Next == "inspect_writer"
	})).Return(&store.ReviewExecution{RunID: fixtureRunID, State: "uncertain"}, nil).Once()
	require.Equal(t, "process_cleanup_uncertain", errorCode(w.execute("o/r", 1, w.serviceCwd, job)))
}

func TestInlinePublicationRecordsInvalidArtifactsDuringDrain(t *testing.T) {
	for name, replace := range map[string]func(*testing.T, string){
		"result replaced with FIFO": func(t *testing.T, dir string) {
			result := filepath.Join(dir, "result.json")
			require.NoError(t, os.Remove(result))
			require.NoError(t, unix.Mkfifo(result, 0600))
		},
		"decisions exceed decode budget": func(t *testing.T, dir string) {
			raw := `{"lens":` + strings.Repeat("[", 20) + "0" + strings.Repeat("]", 20) + "}"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "optional-lens-decisions.json"), []byte(raw), 0600))
		},
		"lens replaced before publication": nil,
	} {
		t.Run(name, func(t *testing.T) {
			w, db, model, job, _, dir := executionFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w.d.commandContext = ctx
			expectCalls(t, db, model, job, []string{"requirements", "correctness", "security", "manager"}, func(call string, _ reviewprocess.Options) (any, error) {
				if call == "manager" && replace == nil {
					lens := executionDocument(false)
					lens.Set("summary", "Replacement after the lens was saved")
					require.NoError(t, reviewprocess.WriteJSON(filepath.Join(dir, "requirements.json"), lens, pyjson.Unicode, false))
				}
				return executionDocument(call == "manager"), nil
			})
			publishing := db.EXPECT().ReviewTransition("job", "owner", "running", "publishing", mock.Anything).RunAndReturn(func(_, _, _, _ string, fields store.ReviewTransition) (*store.ReviewExecution, error) {
				job.State = "publishing"
				job.ResultSHA256 = fields.SHA
				job.Events.Artifacts = fields.Artifacts
				if replace != nil {
					replace(t, dir)
				}
				cancel()
				return job, nil
			}).Once()
			db.EXPECT().ReviewTransition("job", "owner", "publishing", "failed", mock.MatchedBy(func(f store.ReviewTransition) bool {
				return *f.Code == "saved_result_invalid" && *f.Outcome == "verification_required" && *f.Next == "verify"
			})).Return(&store.ReviewExecution{RunID: fixtureRunID, State: "failed"}, nil).Once().NotBefore(publishing)
			require.NoError(t, w.execute("o/r", 1, w.serviceCwd, job))
			require.NoFileExists(t, filepath.Join(w.serviceCwd, "tmp", "review-result.json"))
		})
	}
}

func TestReviewRetryReusesOnlyDigestBoundResults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		attempt int
		digest  func([]byte) string
		reuse   bool
	}{
		{"first attempt", 1, reviewprocess.Digest, false},
		{"missing completion", 2, func([]byte) string { return "" }, false},
		{"replaced artifact", 2, func([]byte) string { return reviewprocess.Digest([]byte("old")) }, false},
		{"matching completion", 2, reviewprocess.Digest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make(map[string]store.ReviewCall)
			e := execution{directory: t.TempDir(), attempt: tc.attempt, job: &store.ReviewExecution{RunID: fixtureRunID, Events: store.ReviewEvents{Calls: events}}}
			for _, artifact := range []struct {
				name  string
				value *pyjson.Object
			}{
				{"correctness", executionDocument(false)},
				{"manager-routing", pyjson.O("decisions", []any{pyjson.O("lens", "reuse", "launch", true, "reason", "Fixture")})},
			} {
				raw, err := encoded(artifact.value, pyjson.Indent)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(e.callArtifactPath(artifact.name, 1), raw, 0600))
				if digest := tc.digest(raw); digest != "" {
					events[callCompletionKey(artifact.name, 1)] = store.ReviewCall{SHA256: digest}
				}
			}
			lenses, err := e.completedLenses([]string{"correctness"})
			require.NoError(t, err)
			_, reused := lenses.Lookup("correctness")
			require.Equal(t, tc.reuse, reused)
			_, routing := e.completedRouting([]string{"reuse"})
			require.Equal(t, tc.reuse, routing != nil)
			if tc.reuse {
				require.Equal(t, events[callCompletionKey("correctness", 1)].SHA256, e.artifactHashes["correctness"])
			}
		})
	}
}

func TestReviewRetryRoutingUsesCurrentFloor(t *testing.T) {
	for _, tc := range []struct {
		name         string
		replaceFloor bool
		calls        []string
		wantReason   string
	}{
		{"all floor results reused", false, []string{"concurrency", "manager"}, "Prior routing"},
		{"one floor result replaced", true, []string{"correctness", "manager-routing", "concurrency", "manager"}, "Updated routing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, db, model, job, request, dir := executionFixture(t)
			job.AttemptCount = 2
			events := make(map[string]store.ReviewCall)
			job.Events.Calls = events
			floor := array(request.Get("lenses"))
			request.Set("lenses", append(floor, "concurrency"))
			request.Set("optional_lenses", pyjson.O("concurrency", pyjson.O("criterion", "manager_high_risk", "evidence", "Concurrency fixture")))
			saveRequest(t, dir, job, request)
			routing := func(reason string) *pyjson.Object {
				return pyjson.O("decisions", []any{pyjson.O("lens", "concurrency", "launch", true, "reason", reason)})
			}
			saveCompleted := func(name string, value any) {
				raw, err := encoded(value, pyjson.Unicode)
				require.NoError(t, err)
				require.NoError(t, reviewprocess.AtomicWrite(filepath.Join(dir, name+".json"), raw))
				events[callCompletionKey(name, 1)] = store.ReviewCall{SHA256: reviewprocess.Digest(raw)}
			}
			for _, name := range floor {
				saveCompleted(name.(string), executionDocument(false))
			}
			saveCompleted("manager-routing", routing("Prior routing"))
			if tc.replaceFloor {
				replaced := executionDocument(false)
				replaced.Set("summary", "Unanchored replacement")
				require.NoError(t, reviewprocess.WriteJSON(filepath.Join(dir, "correctness.json"), replaced, pyjson.Unicode, false))
			}
			expectCalls(t, db, model, job, tc.calls, func(call string, options reviewprocess.Options) (any, error) {
				switch call {
				case "manager-routing":
					require.Contains(t, options.Prompt, "Rerun correctness result")
					return routing("Updated routing"), nil
				case "correctness":
					result := executionDocument(false)
					result.Set("summary", "Rerun correctness result")
					return result, nil
				default:
					return executionDocument(call == "manager"), nil
				}
			})
			db.EXPECT().ReviewTransition("job", "owner", "running", "publishing", mock.Anything).RunAndReturn(func(_, _, _, _ string, f store.ReviewTransition) (*store.ReviewExecution, error) {
				job.State = "publishing"
				job.ResultSHA256 = f.SHA
				job.Events.Artifacts = f.Artifacts
				return job, nil
			}).Once()
			expectPublication(t, w, db, job, false)
			require.NoError(t, w.execute("o/r", 1, w.serviceCwd, job))
			decisions, err := reviewprocess.ReadMetadata(filepath.Join(dir, "optional-lens-decisions.json"))
			require.NoError(t, err)
			require.Contains(t, text(object(object(decisions).Get("concurrency")), "reason"), tc.wantReason)
		})
	}
}
