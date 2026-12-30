package prwatcher

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestPassContractResetContinuesReviewFix(t *testing.T) {
	for _, mode := range []string{"active_reset", "blocked_reset", "configured_second_round", "unchanged", "read_error", "reset_error", "comment_error"} {
		t.Run(mode, func(t *testing.T) {
			db, fetch, h, n := NewMockStore(t), NewMockRealityFetcher(t), NewMockHandoffs(t), NewMockNotifier(t)
			run := reconcileRun()
			run.Set("pr_review_fix_rounds", 1)
			resetStatus := "pr_open"
			if mode == "blocked_reset" {
				run.Set("status", "blocked")
				resetStatus = "ready"
			}
			reality := reconcileReality()
			row := reviewRow(111, "valid_must_fix", "unresolved")
			deps := PassDependencies{DB: db, Fetch: fetch, Handoffs: h, Notifier: n, Stderr: &bytes.Buffer{}}
			db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			fetch.EXPECT().FetchPRReality("o/r", 45, 4).Return(reality, nil).Once()
			db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID, pyjson.Str(run.Get("status")), 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
			current := run
			deps.FetchIssueContract = func(string, int) (string, string, error) {
				if mode == "read_error" {
					return "", "", errors.New("read failed")
				}
				return "new contract", "2026-11-08T00:00:00Z", nil
			}
			if mode != "read_error" {
				var reset *pyjson.Object
				var err error
				if mode == "active_reset" || mode == "blocked_reset" || mode == "comment_error" {
					reset = run.Copy()
					reset.Set("status", resetStatus)
					reset.Set("pr_review_fix_rounds", 0)
					md := objectOrEmpty(reset.Get("metadata")).Copy()
					md.Set("pr_review_contract", pyjson.O("comment_pending", true))
					reset.Set("metadata", md)
					current = reset
				}
				if mode == "reset_error" {
					err = errors.New("reset failed")
				}
				call := db.EXPECT().ResetPRReviewContract(fixtureMatch[*store.WatcherRun](run), "new contract", "2026-11-08T00:00:00Z").Return(fixtureAs[store.WatcherRun](reset), err).Once()
				if reset != nil {
					var notifyErr error
					if mode == "comment_error" {
						notifyErr = errors.New("GitHub unavailable")
					}
					sent := n.EXPECT().ContractReset(fixtureMatch[*store.WatcherRun](reset), contractResetMessage).Return(notifyErr).Once().NotBefore(call)
					if notifyErr == nil {
						current = reset.Copy()
						md := objectOrEmpty(reset.Get("metadata")).Copy()
						md.Set("pr_review_contract", pyjson.O("comment_pending", false))
						current.Set("metadata", md)
						db.EXPECT().AcknowledgePRReviewContractComment(fixtureMatch[*store.WatcherRun](reset)).Return(fixtureAs[store.WatcherRun](current), nil).Once().NotBefore(sent)
					}
				}
			}
			if mode == "read_error" || mode == "reset_error" || mode == "comment_error" {
				_, err := CheckOnce(deps)
				require.NoError(t, err)
				return
			}
			if mode == "blocked_reset" {
				rows, err := CheckOnce(deps)
				require.NoError(t, err)
				require.Empty(t, rows)
				return
			}
			if mode == "configured_second_round" {
				deps.Repositories = map[string]config.Repository{"o/r": {PRReviewFixMaxRounds: 2, ReviewImportanceThreshold: 4}}
			}
			db.EXPECT().MarkRequiredCheckFailuresObsolete(fixtureRunID, 45, "abc").Return(nil, nil).Once()
			db.EXPECT().PruneCIRetryValidationUnavailable(fixtureRunID, mock.Anything).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](current), Applied: true}, nil).Once()
			db.EXPECT().ListReviewComments(fixtureRunID).Return(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}), nil).Twice()
			if mode == "unchanged" {
				blocked := run.Copy()
				blocked.Set("status", "blocked")
				db.EXPECT().MarkBlocked(fixtureRunID, mock.Anything, mock.Anything, []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](blocked), nil).Once()
				n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](blocked), mock.Anything).Return(nil).Once()
				n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](blocked), true).Return(nil).Once()
				rows, err := CheckOnce(deps)
				require.NoError(t, err)
				require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{blocked}), rows)
				return
			}
			fixing := current.Copy()
			fixing.Set("status", "fixing")
			claim := db.EXPECT().MarkPRWatcherFixing(fixtureRunID, mock.Anything, mock.Anything).Run(func(_ string, _ *big.Int, f store.PRFields) { require.True(t, f.IncrementFixRounds) }).Return(fixtureAs[store.WatcherRun](fixing), nil).Once()
			h.EXPECT().ReviewFix(fixtureMatch[*store.WatcherRun](fixing), reality, []string{"key-111"}).Return(fixtureDelivery(pyjson.O()), nil).Once().NotBefore(claim)
			db.EXPECT().UpdatePRFields(fixtureRunID, mock.Anything).Return(fixtureAs[store.WatcherRun](fixing), nil).Once()
			rows, err := CheckOnce(deps)
			require.NoError(t, err)
			require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{fixing}), rows)
		})
	}
}

func TestFetchIssueContract(t *testing.T) {
	for _, tc := range []struct {
		name, editor, permission string
		permitted, edited, fail  bool
	}{
		{name: "owner", editor: "O", permitted: true, edited: true},
		{name: "maintainer", editor: "maintainer", permission: "maintain", permitted: true, edited: true},
		{name: "write", editor: "writer", permission: "write", permitted: true, edited: true},
		{name: "admin", editor: "admin", permission: "admin", permitted: true, edited: true},
		{name: "external_author", editor: "external", permission: "read", edited: true},
		{name: "triage", editor: "triager", permission: "triage", edited: true},
		{name: "no_permission", editor: "external", permission: "none", edited: true},
		{name: "unknown_permission", editor: "external", permission: "future", edited: true},
		{name: "missing_editor", edited: true},
		{name: "never_edited", editor: "o"},
		{name: "permission_unavailable", editor: "external", edited: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, g, _ := client(t)
			var edited any
			if tc.edited {
				edited = "2026-11-08T00:00:00Z"
			}
			raw, err := pyjson.EncodeEvidence(pyjson.O("data", pyjson.O("repository", pyjson.O("issue", pyjson.O("body", "contract", "lastEditedAt", edited, "editor", pyjson.O("login", tc.editor))))), pyjson.ASCII)
			require.NoError(t, err)
			expect(g, []string{"gh", "api", "graphql", "-f", `query=query($owner:String!,$name:String!,$issue:Int!){repository(owner:$owner,name:$name){issue(number:$issue){body lastEditedAt editor{login}}}}`, "-f", "owner=o", "-f", "name=r", "-F", "issue=12"}, 0, string(raw), "")
			if tc.edited && tc.editor != "" && tc.editor != "O" && tc.editor != "o" {
				result := Result{Out: `{"permission":"` + tc.permission + `"}`}
				if tc.fail {
					result = Result{Code: 403, Err: "permission lookup denied"}
				}
				expect(g, []string{"gh", "api", "repos/o/r/collaborators/" + tc.editor + "/permission"}, result.Code, result.Out, result.Err)
			}
			body, at, err := c.FetchIssueContract("o/r", 12)
			if tc.fail {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "contract", body)
			require.Equal(t, tc.permitted, at != "")
		})
	}
	for _, raw := range []string{
		`{"data":{"repository":{"issue":null}}}`,
		`{"errors":[{"message":"unavailable"}]}`,
		`{"data":{"repository":{"issue":{"body":"contract","lastEditedAt":"bad"}}}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			c, g, _ := client(t)
			g.EXPECT().Run(mock.Anything).Return(Result{Out: string(raw)}, nil).Once()
			_, _, err := c.FetchIssueContract("o/r", 12)
			require.Error(t, err)
		})
	}
}

func TestPendingContractResetCommentRecovery(t *testing.T) {
	db, n := NewMockStore(t), NewMockNotifier(t)
	run := reconcileRun()
	run.Set("pr_review_fix_rounds", 0)
	objectOrEmpty(run.Get("metadata")).Set("pr_review_contract", pyjson.O("comment_pending", true, "body_sha256", "hash", "last_edited_at", "2026-11-08T00:00:00Z"))
	d := PassDependencies{DB: db, Notifier: n, FetchIssueContract: func(string, int) (string, string, error) {
		t.Fatal("pending obligation must be retried before fetching or resetting")
		return "", "", nil
	}}
	first := n.EXPECT().ContractReset(fixtureMatch[*store.WatcherRun](run), contractResetMessage).Return(errors.New("GitHub unavailable")).Once()
	row, err := d.observeIssueContract(fixtureAs[store.WatcherRun](run), "o/r", 12, true)
	require.Error(t, err)
	require.Nil(t, row)
	require.Equal(t, true, objectOrEmpty(objectOrEmpty(run.Get("metadata")).Get("pr_review_contract")).Get("comment_pending"))
	// A fresh watcher after restart receives the durable row. Only the comment
	// retries, even if the repair allowance has since been spent.
	run.Set("pr_review_fix_rounds", 1)
	second := n.EXPECT().ContractReset(fixtureMatch[*store.WatcherRun](run), contractResetMessage).Return(nil).Once().NotBefore(first)
	ack := run.Copy()
	md := objectOrEmpty(run.Get("metadata")).Copy()
	md.Set("pr_review_contract", pyjson.O("comment_pending", false))
	ack.Set("metadata", md)
	db.EXPECT().AcknowledgePRReviewContractComment(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.WatcherRun](ack), nil).Once().NotBefore(second)
	fresh := PassDependencies{DB: db, Notifier: n}
	row, err = fresh.observeIssueContract(fixtureAs[store.WatcherRun](run), "o/r", 12, false)
	require.NoError(t, err)
	requireFixture(t, ack, row)
	require.True(t, pyjson.Equal(1, fixtureJSON(row).Get("pr_review_fix_rounds")))
	// Delivered obligations do not post again.
	row, err = fresh.observeIssueContract(fixtureAs[store.WatcherRun](ack), "o/r", 12, false)
	require.NoError(t, err)
	requireFixture(t, ack, row)
}

func TestPassKeepsBlockedRunStopped(t *testing.T) {
	for _, kind := range []string{"ci_green", "review", "pending", "merged"} {
		t.Run(kind, func(t *testing.T) {
			db, fetch, n := NewMockStore(t), NewMockRealityFetcher(t), NewMockNotifier(t)
			run := reconcileRun()
			run.Set("status", "blocked")
			run.Set("block_reason", "owner decision")
			reality := reconcileReality()
			switch kind {
			case "ci_green":
				reality.CIGreen = true
			case "review":
				reality.ReviewComments = []ReviewComment{{CommentID: "111", Source: "inline", Body: "must fix"}}
			case "pending":
				reality.CIGreen = false
				reality.RequiredChecks = []RequiredCheck{{Name: "test", State: "PENDING", Bucket: "pending"}}
			case "merged":
				reality.Merged = true
			}
			db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			fetch.EXPECT().FetchPRReality("o/r", 45, 4).Return(reality, nil).Once()
			db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID, "blocked", 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
			if kind == "merged" {
				done := run.Copy()
				done.Set("status", "done")
				db.EXPECT().MarkDone(fixtureRunID, mock.Anything, []string{"blocked"}).Return(fixtureAs[store.WatcherRun](done), nil).Once()
				n.EXPECT().Done(fixtureMatch[*store.WatcherRun](run)).Return(false, nil).Once()
			}
			rows, err := CheckOnce(PassDependencies{DB: db, Fetch: fetch, Notifier: n, Stderr: &bytes.Buffer{}})
			require.NoError(t, err)
			if kind == "merged" {
				require.Len(t, rows, 1)
				require.Equal(t, "done", fixtureJSON(rows[0]).Get("status"))
			} else {
				require.Empty(t, rows)
				require.Equal(t, "blocked", run.Get("status"))
			}
		})
	}
}

func TestGuardedUpdateKeepsBlockedSource(t *testing.T) {
	for _, target := range []string{"pr_open", "pr_watching", "ready_to_merge", "fixing", "ready", "done", "cancelled"} {
		t.Run(target, func(t *testing.T) {
			db := NewMockStore(t)
			run := reconcileRun()
			run.Set("status", "blocked")
			state := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, nil, nil, &bytes.Buffer{})
			result := run.Copy()
			result.Set("status", target)
			if target == "done" {
				db.EXPECT().MarkDone(fixtureRunID, mock.Anything, []string{"blocked"}).Return(fixtureAs[store.WatcherRun](result), nil).Once()
			}
			if target == "cancelled" {
				db.EXPECT().UpdatePRFields(fixtureRunID, mock.MatchedBy(func(f store.PRFields) bool { return *f.Status == "cancelled" })).Return(fixtureAs[store.WatcherRun](result), nil).Once()
			}
			got, applied, err := state.guardedUpdate(target, fixtureAs[store.WatcherMetadata](pyjson.O()), false, nil, false)
			require.NoError(t, err)
			terminal := target == "done" || target == "cancelled"
			require.Equal(t, terminal, applied)
			if terminal {
				requireFixture(t, result, got)
			} else {
				requireFixture(t, run, got)
			}
		})
	}
}
