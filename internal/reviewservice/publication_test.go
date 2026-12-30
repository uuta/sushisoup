package reviewservice

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/store"
	"golang.org/x/sys/unix"
)

func publicationFixture(t *testing.T) (*worker, *MockStore, *store.ReviewExecution, *pyjson.Object, string) {
	t.Helper()
	w, db, _, job, request, dir := executionFixture(t)
	job.State = "publishing"
	manager := executionDocument(true)
	require.NoError(t, reviewprocess.WriteJSON(filepath.Join(dir, "manager.json"), manager, pyjson.Unicode, false))
	require.NoError(t, reviewprocess.WriteJSON(filepath.Join(dir, "result.json"), manager, pyjson.Indent, true))
	anchors := &store.ReviewArtifactHashes{Version: 1, Lenses: make(map[string]string)}
	for _, name := range []string{"manager", "requirements", "correctness", "security"} {
		if name != "manager" {
			require.NoError(t, reviewprocess.WriteJSON(filepath.Join(dir, name+".json"), executionDocument(false), pyjson.Unicode, false))
		}
		raw, err := os.ReadFile(filepath.Join(dir, name+".json"))
		require.NoError(t, err)
		if name == "manager" {
			anchors.Manager = reviewprocess.Digest(raw)
		} else {
			anchors.Lenses[name] = reviewprocess.Digest(raw)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "result.json"))
	require.NoError(t, err)
	job.ResultSHA256 = pointer(reviewprocess.Digest(raw))
	job.Events.Artifacts = anchors
	require.NoError(t, reviewprocess.WriteJSON(filepath.Join(dir, "optional-lens-decisions.json"), pyjson.O(), pyjson.Unicode, false))
	return w, db, job, request, dir
}
func TestReviewPublishing(t *testing.T) {
	for _, name := range []string{"success", "assignment-changed", "head-moved", "diff-replaced", "diff-unreadable", "result-missing", "result-changed", "result-directory", "result-fifo", "result-oversized", "request-fifo", "decisions-fifo", "request-missing", "decisions-missing", "decisions-malformed", "metrics-unreadable", "identical-export", "locked-request-changed", "locked-diff-changed", "already-completed", "manager-changed", "lens-changed", "generation-changed", "execution-changed", "pr-open"} {
		t.Run("review-publishing-"+name, func(t *testing.T) {
			w, db, job, request, dir := publicationFixture(t)
			path := filepath.Join(dir, "result.json")
			code := ""
			locked := true
			stale := false
			switch name {
			case "assignment-changed", "generation-changed", "execution-changed", "pr-open":
				stale = true
			case "head-moved":
				setHead(t, w.d.Git, strings.Repeat("f", 40))
				stale = true
			case "diff-replaced", "diff-unreadable", "locked-diff-changed":
				artifactDiff(t, dir, request)
				saveRequest(t, dir, job, request)
				if name == "diff-replaced" {
					require.NoError(t, os.WriteFile(filepath.Join(dir, "full.diff"), []byte("replacement"), 0600))
					code = "diff_artifact_invalid"
				}
				if name == "diff-unreadable" {
					require.NoError(t, os.Chmod(filepath.Join(dir, "full.diff"), 0000))
					t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "full.diff"), 0600) })
					_, err := os.ReadFile(filepath.Join(dir, "full.diff"))
					require.ErrorIs(t, err, os.ErrPermission)
					code = "saved_result_invalid"
				}
			case "result-missing":
				require.NoError(t, os.Remove(path))
				code = "saved_result_missing"
				locked = false
			case "result-changed":
				require.NoError(t, os.WriteFile(path, []byte("{}"), 0600))
				code = "saved_result_invalid"
				locked = false
			case "result-oversized":
				require.NoError(t, os.Truncate(path, 1<<30))
				code = "saved_result_invalid"
				locked = false
			case "result-directory":
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Mkdir(path, 0700))
				code = "saved_result_invalid"
				locked = false
			case "result-fifo", "request-fifo", "decisions-fifo":
				artifact := map[string]string{"result-fifo": "result.json", "request-fifo": "request.json", "decisions-fifo": "optional-lens-decisions.json"}[name]
				path := filepath.Join(dir, artifact)
				require.NoError(t, os.Remove(path))
				require.NoError(t, unix.Mkfifo(path, 0600))
				code = "saved_result_invalid"
				locked = false
			case "request-missing":
				require.NoError(t, os.Remove(filepath.Join(dir, "request.json")))
				code = "saved_result_invalid"
				locked = false
			case "manager-changed", "lens-changed":
				artifact := "manager"
				if name == "lens-changed" {
					artifact = "security"
				}
				require.NoError(t, os.WriteFile(filepath.Join(dir, artifact+".json"), []byte("{}"), 0600))
				code = "saved_result_invalid"
				locked = false
			case "decisions-missing":
				require.NoError(t, os.Remove(filepath.Join(dir, "optional-lens-decisions.json")))
			case "decisions-malformed":
				require.NoError(t, os.WriteFile(filepath.Join(dir, "optional-lens-decisions.json"), []byte("{"), 0600))
				code = "saved_result_invalid"
				locked = false
			case "metrics-unreadable":
				require.NoError(t, os.Mkdir(filepath.Join(dir, "metrics.json"), 0700))
			case "identical-export":
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, reviewprocess.ExportReviewResult(w.serviceCwd, raw))
			case "locked-request-changed":
				code = "saved_result_invalid"
			}
			var before os.FileInfo
			export := filepath.Join(w.serviceCwd, "tmp/review-result.json")
			if name == "identical-export" {
				var err error
				before, err = os.Stat(export)
				require.NoError(t, err)
			}
			if locked {
				tx := NewMockPublishTx(t)
				db.EXPECT().ReviewLockedRun(fixtureRunID, mock.Anything).RunAndReturn(func(_ string, fn func(PublishTx, *store.ReviewRunSnapshot) error) error {
					if name == "locked-request-changed" {
						job.RequestSHA256 = strings.Repeat("f", 64)
					}
					if name == "locked-diff-changed" {
						require.NoError(t, os.WriteFile(filepath.Join(dir, "full.diff"), []byte("changed under lock"), 0600))
					}
					run := &store.ReviewRunSnapshot{RunID: fixtureRunID, Status: "reviewing", Metadata: store.ReviewRunMetadata{ExecutionID: pointer("job"), Generation: job.Generation}}
					switch name {
					case "assignment-changed":
						run.Status = "engineering"
					case "generation-changed":
						run.Metadata.Generation = 0
					case "execution-changed":
						run.Metadata.ExecutionID = pointer("new")
					case "pr-open":
						pr := 7
						run.PRNumber = &pr
					}
					return fn(tx, run)
				}).Once()
				current := *job
				if name == "already-completed" {
					current.State = "completed"
				}
				if name == "locked-request-changed" {
					current.RequestSHA256 = strings.Repeat("f", 64)
				}
				tx.EXPECT().ExecutionForUpdate("job").Return(&current, nil).Once()
				if name == "locked-diff-changed" {
					code = "diff_artifact_invalid"
				}
				if code == "" && name != "already-completed" {
					tx.EXPECT().PersistReviewResult(mock.MatchedBy(func(p store.ReviewPublication) bool {
						return p.ExecutionID == current.ExecutionID && deref(p.ResultSHA256) == deref(current.ResultSHA256)
					})).Run(func(p store.ReviewPublication) {
						if name == "decisions-missing" {
							require.Empty(t, p.Decisions)
						}
						if name == "metrics-unreadable" {
							require.Empty(t, p.Metrics.InputBytes)
						}
					}).Return(nil).Once()
					if stale {
						tx.EXPECT().PublishObsolete("job").Return(nil).Once()
					} else {
						tx.EXPECT().PublishComplete("job").Return(nil).Once()
					}
				}
			}
			if name == "diff-unreadable" || name == "decisions-malformed" {
				workspace := t.TempDir()
				require.NoError(t, os.Mkdir(filepath.Join(workspace, ".worktrees"), 0700))
				require.NoError(t, os.Symlink(w.serviceCwd, filepath.Join(workspace, ".worktrees/1")))
				w.identity = store.Identity{Runner: "test", Machine: "test"}
				db.EXPECT().ReviewActive().Return([]*store.ReviewRunSnapshot{selectedRun()}, nil).Once()
				db.EXPECT().ReviewCurrent(fixtureRunID).Return(job, nil).Once()
				github := w.d.GH.(*MockGitHub)
				github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once()
				db.EXPECT().ReviewTransition("job", "owner", "publishing", "failed", mock.MatchedBy(func(f store.ReviewTransition) bool {
					return *f.Code == "saved_result_invalid" && *f.Outcome == "verification_required" && *f.Next == "verify"
				})).Return(&store.ReviewExecution{RunID: fixtureRunID, State: "failed"}, nil).Once()
				db.EXPECT().ReviewBlockFailed(fixtureRunID).Return("Invalid saved review artifact", nil).Once()
				github.EXPECT().Run(mock.MatchedBy(func(args []string) bool {
					return len(args) == 7 && args[1] == "comment" && args[4] == "o/r" && strings.Contains(args[6], "Invalid saved review artifact")
				})).Return(gh.Result{}).Once()
				require.NoError(t, w.once([]config.Repository{{FullName: "o/r", Enabled: true, WorkspaceRoot: workspace}}, "owner"))
				require.NoFileExists(t, export)
				return
			}
			err := w.publish("o/r", 1, w.serviceCwd, job)
			if code == "" {
				require.NoError(t, err)
			} else {
				require.Equal(t, code, errorCode(err))
			}
			if code == "" && !stale && name != "already-completed" {
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				got, err := os.ReadFile(export)
				require.NoError(t, err)
				require.Equal(t, raw, got)
			} else {
				require.NoFileExists(t, export)
			}
			if before != nil {
				after, err := os.Stat(export)
				require.NoError(t, err)
				require.True(t, os.SameFile(before, after))
				require.Equal(t, before.ModTime(), after.ModTime())
			}
		})
	}
}

func TestReviewDiffArtifacts(t *testing.T) {
	for _, name := range []string{"missing", "size", "hash", "symlink"} {
		t.Run("review-diff-"+name, func(t *testing.T) {
			w, _, _, request, dir := publicationFixture(t)
			artifactDiff(t, dir, request)
			path := filepath.Join(dir, "full.diff")
			switch name {
			case "missing":
				require.NoError(t, os.Remove(path))
			case "size":
				require.NoError(t, os.WriteFile(path, []byte("wrong size"), 0600))
			case "hash":
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				raw[0] ^= 1
				require.NoError(t, os.WriteFile(path, raw, 0600))
			case "symlink":
				require.NoError(t, os.Rename(path, path+".original"))
				require.NoError(t, os.Symlink(path+".original", path))
			}
			_, err := reviewprocess.ValidateDiff(w.serviceCwd, dir, request, nil)
			want := "diff_artifact_invalid"
			if name == "missing" {
				want = "diff_artifact_missing"
			}
			require.Equal(t, want, errorCode(err))
		})
	}
}

func TestPublicationRetryChecksHeadDuringDrain(t *testing.T) {
	for _, stale := range []bool{false, true} {
		name := "current"
		if stale {
			name = "head-changed"
		}
		t.Run(name, func(t *testing.T) {
			w, db, job, request, dir := publicationFixture(t)
			artifactDiff(t, dir, request)
			saveRequest(t, dir, job, request)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w.d.commandContext = ctx
			w.d.Stop = ctx
			now := time.Unix(0, 0)
			clockReads := 0
			w.d.publicationNow = func() time.Time { clockReads++; return now }
			run := &store.ReviewRunSnapshot{RunID: fixtureRunID, Status: "reviewing", Metadata: store.ReviewRunMetadata{ExecutionID: pointer("job"), Generation: 1}}
			tx := NewMockPublishTx(t)
			db.EXPECT().ReviewLockedRun(fixtureRunID, mock.Anything).RunAndReturn(func(_ string, fn func(PublishTx, *store.ReviewRunSnapshot) error) error {
				cancel()
				if stale {
					setHead(t, w.d.Git, strings.Repeat("f", 40))
				}
				return fn(tx, run)
			}).Once()
			tx.EXPECT().ExecutionForUpdate("job").Return(nil, &pgconn.PgError{Code: "57014"}).Once()
			db.EXPECT().ReviewLockedRun(fixtureRunID, mock.Anything).RunAndReturn(func(_ string, fn func(PublishTx, *store.ReviewRunSnapshot) error) error {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				return fn(tx, run)
			}).Once()
			tx.EXPECT().ExecutionForUpdate("job").Run(func(string) {
				require.Zero(t, clockReads)
				now = now.Add(2 * publicationDiffGrace)
			}).Return(job, nil).Once()
			tx.EXPECT().PersistReviewResult(mock.MatchedBy(func(p store.ReviewPublication) bool {
				return p.ExecutionID == job.ExecutionID && deref(p.ResultSHA256) == deref(job.ResultSHA256)
			})).Return(nil).Once()
			if stale {
				tx.EXPECT().PublishObsolete("job").Return(nil).Once()
			} else {
				tx.EXPECT().PublishComplete("job").Return(nil).Once()
			}
			require.NoError(t, w.publish("o/r", 1, w.serviceCwd, job))
		})
	}
}

func TestPublicationDiffStopUsesOneGraceWindow(t *testing.T) {
	now := time.Unix(0, 0)
	stopping := false
	diffStop := publicationDiffStop(func() bool { return stopping }, func() time.Time { return now })
	require.False(t, diffStop())
	now = now.Add(time.Hour)
	require.False(t, diffStop())
	stopping = true
	require.False(t, diffStop())
	now = now.Add(publicationDiffGrace - time.Nanosecond)
	require.False(t, diffStop())
	now = now.Add(time.Nanosecond)
	require.True(t, diffStop())
	require.True(t, diffStop())
}
