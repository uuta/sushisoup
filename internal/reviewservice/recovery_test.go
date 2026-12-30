package reviewservice

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func TestReviewRetryDecision(t *testing.T) {
	for _, tc := range []struct {
		name, reason, state, outcome, next string
		status, exit                       int
	}{
		{"retry", "", "", "", "", 0, 0},
		{"review-retry-exhausted", "attempt_exhausted", "failed", "human_attention", "human", 0, 0},
		{"review-retry-assignment-changed", "assignment_changed", "obsolete", "stale", "obsolete", 0, 0},
		{"review-retry-input-changed", "input_changed", "obsolete", "stale", "obsolete", 0, 0},
		{"review-retry-deadline-too-close", "deadline_too_close", "failed", "verification_required", "verify", 0, 0},
		{"review-retry-head-moved", "", "obsolete", "stale", "obsolete", 0, 0},
		{"review-retry-head-unverifiable", "", "failed", "verification_required", "verify", 0, 0},
		{"claude-401", "", "failed", "verification_required", "verify", 401, 1},
		{"claude-500-nonzero", "", "", "", "", 500, 1},
		{"claude-500-provider-failure", "", "", "", "", 500, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := reviewprotocol.CodeNonzeroExit
			switch {
			case tc.status == 401:
				code = reviewprotocol.CodeProviderSignInFailed
			case tc.status != 0 && tc.exit == 0:
				code = reviewprotocol.CodeProviderFailure
			}
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			job := &store.ReviewExecution{RunID: fixtureRunID, ExecutionID: "job", OwnerToken: pointer("owner"), ArtifactRelativePath: "tmp/review-executions/job", DeadlineAt: store.ReviewTimestamp(time.Now().Add(time.Hour).Format(time.RFC3339Nano)), AttemptCount: 1, HeadSHA: strings.Repeat("a", 40), RequestSHA256: strings.Repeat("b", 64)}
			require.NoError(t, os.MkdirAll(filepath.Join(root, "tmp/review-executions/job"), 0700))
			profile, err := reviewprotocol.Specification(reviewprotocol.Lightweight)
			require.NoError(t, err)
			if tc.status != 0 {
				if err := exec.Command("/usr/bin/unshare", "--user", "--map-current-user", "--mount", "/usr/bin/bwrap",
					"--unshare-pid", "--ro-bind", "/", "/", "--", "/bin/true").Run(); err != nil {
					t.Skipf("Linux sandbox unavailable: %v", err)
				}
				profile.Get("lenses").(*pyjson.Object).Set("combined", []any{"claude", "claude-opus-5-5", "medium"})
			}
			request := pyjson.O("contract", "Acceptance criterion", "verification", "go test", "diff", "patch", "lenses", []any{"combined"}, "optional_lenses", pyjson.O(), "dropped_lenses", pyjson.O(), "review_profile", profile)
			raw, err := encoded(request, pyjson.Canonical)
			require.NoError(t, err)
			job.RequestSHA256 = reviewprocess.Digest(raw)
			require.NoError(t, os.WriteFile(filepath.Join(root, "tmp/review-executions/job/request.json"), raw, 0600))
			require.NoError(t, os.MkdirAll(filepath.Join(root, "app/provider_tips"), 0700))
			for _, engine := range []string{"codex", "claude"} {
				require.NoError(t, os.WriteFile(filepath.Join(root, "app/provider_tips", engine+".txt"), nil, 0600))
			}
			script := "#!/bin/sh\ncase \"$3\" in diff) exit 0;; rev-parse) printf '" + strings.Repeat("a", 40) + "\\n';; *) exit 9;; esac\n"
			require.NoError(t, os.WriteFile(d.Git, []byte(script), 0700))
			db.EXPECT().ReviewCallEvent("job", "owner", "combined_policy_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewCallEvent("job", "owner", "combined_failure_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewCallEvent("job", "owner", "failed_call", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewEvent("job", "owner", "combined_started").Return(nil).Once()
			if tc.status != 0 {
				db.EXPECT().ReviewEvent("job", "owner", "combined_first_event").Return(nil).Once()
				d.Model = &reviewprocess.Runner{}
				env := map[string]string{"HOME": root, "PATH": root + ":/usr/bin:/bin"}
				d.LookupEnv = func(key string) (string, bool) { v, ok := env[key]; return v, ok }
				fixture := fmt.Sprintf("#!/bin/sh\n/bin/cat >/dev/null\nprintf '%%s\\n' '{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"api_error_status\":%d}'\nexit %d\n", tc.status, tc.exit)
				require.NoError(t, os.WriteFile(filepath.Join(root, "claude"), []byte(fixture), 0700))
			} else {
				model := NewMockModel(t)
				d.Model = model
				model.EXPECT().Run(mock.Anything).RunAndReturn(func(reviewprocess.Options) (any, error) {
					if tc.name == "review-retry-head-moved" {
						script = strings.ReplaceAll(script, strings.Repeat("a", 40), strings.Repeat("f", 40))
					}
					if tc.name == "review-retry-head-unverifiable" {
						script = "#!/bin/sh\nexit 1\n"
					}
					require.NoError(t, os.WriteFile(d.Git, []byte(script), 0700))
					return nil, executionError(code)
				}).Once()
			}
			if code != reviewprotocol.CodeProviderSignInFailed && tc.name != "review-retry-head-moved" && tc.name != "review-retry-head-unverifiable" {
				var retry *store.ReviewExecution
				if tc.state == "" {
					retry = &store.ReviewExecution{RunID: fixtureRunID, State: "queued"}
				}
				db.EXPECT().ReviewRetry(fixtureRunID, "job", "owner", string(code), strings.Repeat("a", 40), job.RequestSHA256).Return(retry, tc.reason, nil).Once()
			}
			if tc.state != "" {
				// Literals replace app.review_service.execute_review failure classification.
				db.EXPECT().ReviewTransition("job", "owner", "running", tc.state, mock.MatchedBy(func(f store.ReviewTransition) bool {
					return *f.Code == string(code) && *f.Outcome == tc.outcome && *f.Next == tc.next
				})).Return(nil, nil).Once()
			}
			var errout bytes.Buffer
			w := worker{db: db, d: d, serviceCwd: root, tipsCheckout: root, errout: &errout}
			require.Equal(t, string(code), errorCode(w.execute("o/r", 1, root, job)))
		})
	}
}
func lensExecution(t *testing.T) (*execution, *MockStore, *MockModel) {
	t.Helper()
	db := NewMockStore(t)
	model := NewMockModel(t)
	d, root := isolatedDependencies(t, db)
	d.Model = model
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app/provider_tips"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app/provider_tips/codex.txt"), nil, 0600))
	profile, err := reviewprotocol.Specification(reviewprotocol.Standard)
	require.NoError(t, err)
	return &execution{w: &worker{db: db, serviceCwd: root, tipsCheckout: root, d: d}, worktree: root, directory: root, id: "job", owner: "old-owner", profile: profile, request: pyjson.O(), attempt: 1, deadline: time.Now().Add(time.Hour), metrics: pyjson.O("model_call_count", 0, "model_calls_by_stage", pyjson.O("floor", 0, "manager", 0), "input_bytes_by_lens", pyjson.O())}, db, model
}
func TestReviewOwnerLoss(t *testing.T) {
	for _, name := range []string{"review-owner-lens", "review-owner-manager"} {
		t.Run(name, func(t *testing.T) {
			e, db, model := lensExecution(t)
			call := "requirements"
			if name == "review-owner-manager" {
				call = "manager"
			}
			db.EXPECT().ReviewCallEvent("job", "old-owner", call+"_policy_attempt_1", mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewEvent("job", "old-owner", call+"_started").Return(nil).Once()
			lost := fmt.Errorf("review model event ownership changed")
			db.EXPECT().ReviewCallEvent("job", "old-owner", call+"_failure_attempt_1", mock.Anything).Return(lost).Once()
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				// Ownership is replaced while this model call is in flight.
				return nil, lost
			}).Once()
			_, err := e.call(call, []any{"codex", "gpt-6.1-sol", "low"}, "prompt", "floor", "schema.json", lensValidator)
			require.EqualError(t, err, "review model event ownership changed")
			require.NoFileExists(t, filepath.Join(e.directory, call+".json"))
		})
	}
}
func TestReviewSiblingCancel(t *testing.T) {
	e, db, model := lensExecution(t)
	started := make(chan struct{})
	exited := make(chan struct{})
	cancelObserved := make(chan struct{})
	for _, name := range []string{"requirements", "security"} {
		db.EXPECT().ReviewCallEvent("job", "old-owner", name+"_policy_attempt_1", mock.Anything).Return(nil).Once()
		db.EXPECT().ReviewCallEvent("job", "old-owner", name+"_failure_attempt_1", mock.Anything).Return(nil).Once()
		db.EXPECT().ReviewEvent("job", "old-owner", name+"_started").Return(nil).Once()
	}
	model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
		if strings.Contains(o.Prompt, "ONLY the requirements perspective") {
			<-started
			return nil, executionError(reviewprotocol.CodeMalformedStream)
		}
		close(started)
		defer close(exited)
		until := time.Now().Add(500 * time.Millisecond)
		for !o.Cancelled() {
			if time.Now().After(until) {
				return nil, fmt.Errorf("sibling cancellation missing")
			}
			runtime.Gosched()
		}
		close(cancelObserved)
		return nil, executionError(reviewprotocol.CodeCancelled)
	}).Twice()
	err := e.parallel([]string{"requirements", "security"}, pyjson.O(), "prompt", "floor", "schema.json")
	require.Equal(t, "malformed_stream", errorCode(err))
	select {
	case <-exited:
	default:
		t.Fatal("parallel returned before sibling exited")
	}
	select {
	case <-cancelObserved:
	default:
		t.Fatal("sibling exited without observing cancellation")
	}
	require.True(t, e.cancel.Load())
}
