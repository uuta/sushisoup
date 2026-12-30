package cleanup

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func finishedWorkspaceRun() *pyjson.Object {
	return pyjson.O("repository_full_name", "o/r", "github_issue_number", 12, "status", "done", "worktree_basename", "12", "herdr_session", "sushisoup", "herdr_workspace_id", "ws", "herdr_pane_id", "pane", "herdr_terminal_id", "term", "herdr_agent_name", "eng-unit")
}

func TestFinishedWorkspaceSweep(t *testing.T) {
	for _, state := range []string{"closed", "absent", "mismatch"} {
		t.Run(state, func(t *testing.T) {
			db, h := NewMockStore(t), NewMockHerdr(t)
			run := finishedWorkspaceRun()
			snapshot := &herdr.WorkspaceSnapshot{}
			db.EXPECT().ListFinishedWorkspaceRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			h.EXPECT().WorkspaceSnapshot().Return(snapshot, nil).Once()
			h.EXPECT().CloseBoundWorkspace(mock.Anything, "/repo/.worktrees/12", snapshot).Return(state, "reason", nil).Once()
			db.EXPECT().RecordWorkspaceClose(fixtureMatch[*store.WatcherRun](run), fixturePredicate[store.WorkspaceClose](func(m *pyjson.Object) bool {
				return m.Get("state") == state && m.Get("workspace_id") == "ws" && m.Get("reason") == "reason" && m.Get("at") != nil
			})).Return(fixtureAs[store.WatcherRun](run), nil).Once()
			factory := func(session, engine string) (Herdr, error) {
				require.Equal(t, "sushisoup", session)
				require.Equal(t, "codex", engine)
				return h, nil
			}
			repos := map[string]config.Repository{"o/r": {WorkspaceRoot: "/repo"}}
			var logs bytes.Buffer
			SweepFinishedWorkspaces(db, repos, factory, &logs)
			db.EXPECT().ListFinishedWorkspaceRuns().Return(nil, nil).Once()
			SweepFinishedWorkspaces(db, repos, factory, &logs)
			require.Equal(t, state == "mismatch", logs.Len() > 0)
		})
	}
}

func TestCancelledWorkspaceSweepRetainsGitWork(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	git("init", "-q")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.org", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "base")
	tree := filepath.Join(root, ".worktrees", "12")
	git("worktree", "add", "-qb", "feat/12", tree)
	before := git("rev-parse", "refs/heads/feat/12")
	file := filepath.Join(tree, "uncommitted.txt")
	require.NoError(t, os.WriteFile(file, []byte("work in progress"), 0600))

	db, h := NewMockStore(t), NewMockHerdr(t)
	run := finishedWorkspaceRun()
	run.Set("status", "cancelled")
	run.Set("branch_name", "feat/12")
	run.Set("pr_number", 7)
	run.Set("metadata", pyjson.O("cancel_reason", "Work is no longer needed"))
	row := fixtureAs[store.WatcherRun](run)
	identity, err := row.Binding.Identity()
	require.NoError(t, err)
	snapshot := &herdr.WorkspaceSnapshot{}
	db.EXPECT().ListFinishedWorkspaceRuns().Return([]*store.WatcherRun{row}, nil).Once()
	h.EXPECT().WorkspaceSnapshot().Return(snapshot, nil).Once()
	closed := h.EXPECT().CloseBoundWorkspace(identity, tree, snapshot).Return("closed", "finished", nil).Once()
	saved := db.EXPECT().RecordWorkspaceClose(row, mock.MatchedBy(func(marker store.WorkspaceClose) bool {
		return marker.State == "closed" && marker.WorkspaceID == identity.WorkspaceID
	})).Return(row, nil).Once().NotBefore(closed)
	db.EXPECT().ListWorktreeCleanupRuns().Return(nil, nil).Once().NotBefore(saved)

	repos := map[string]config.Repository{"o/r": {Enabled: true, WorkspaceRoot: root}}
	var logs bytes.Buffer
	SweepFinishedWorkspaces(db, repos, func(session, _ string) (Herdr, error) {
		require.Equal(t, identity.Session, session)
		return h, nil
	}, &logs)
	SweepFinishedWorktrees(context.Background(), db, repos, NewMockMergeObserver(t), &logs, nil)
	require.Empty(t, logs.String())
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "work in progress", string(content))
	require.Equal(t, before, git("rev-parse", "refs/heads/feat/12"))
}

func TestWorkspaceSnapshotFailureRetriesWholeSweep(t *testing.T) {
	for _, class := range []string{"ServerAbsent", "HerdrTimeout", "MalformedJSON"} {
		t.Run(class, func(t *testing.T) {
			db, a, b := NewMockStore(t), NewMockHerdr(t), NewMockHerdr(t)
			one, two := finishedWorkspaceRun(), finishedWorkspaceRun()
			two.Set("herdr_session", "second")
			db.EXPECT().ListFinishedWorkspaceRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{one, two}), nil).Twice()
			a.EXPECT().WorkspaceSnapshot().Return(&herdr.WorkspaceSnapshot{}, nil).Twice()
			b.EXPECT().WorkspaceSnapshot().Return(nil, herdr.Failure(reviewprotocol.Class(class), "unavailable", nil)).Once()
			b.EXPECT().WorkspaceSnapshot().Return(&herdr.WorkspaceSnapshot{}, nil).Once()
			a.EXPECT().CloseBoundWorkspace(mock.Anything, mock.Anything, mock.Anything).Return("closed", "ok", nil).Once()
			b.EXPECT().CloseBoundWorkspace(mock.Anything, mock.Anything, mock.Anything).Return("absent", "gone", nil).Once()
			db.EXPECT().RecordWorkspaceClose(mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](one), nil).Twice()
			factory := func(session, engine string) (Herdr, error) {
				if session == "second" {
					return b, nil
				}
				return a, nil
			}
			var logs bytes.Buffer
			SweepFinishedWorkspaces(db, nil, factory, &logs)
			a.AssertNotCalled(t, "CloseBoundWorkspace", mock.Anything, mock.Anything, mock.Anything)
			db.AssertNotCalled(t, "RecordWorkspaceClose", mock.Anything, mock.Anything)
			SweepFinishedWorkspaces(db, nil, factory, &logs)
		})
	}
}

func TestWorkspaceSnapshotOncePerSession(t *testing.T) {
	db, h := NewMockStore(t), NewMockHerdr(t)
	one, two := finishedWorkspaceRun(), finishedWorkspaceRun()
	legacy := pyjson.O("status", "done")
	db.EXPECT().ListFinishedWorkspaceRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{one, two, legacy}), nil).Once()
	h.EXPECT().WorkspaceSnapshot().Return(&herdr.WorkspaceSnapshot{}, nil).Once()
	h.EXPECT().CloseBoundWorkspace(mock.Anything, mock.Anything, mock.Anything).Return("closed", "ok", nil).Twice()
	db.EXPECT().RecordWorkspaceClose(mock.Anything, mock.Anything).Return(nil, nil).Twice()
	SweepFinishedWorkspaces(db, nil, func(string, string) (Herdr, error) { return h, nil }, &bytes.Buffer{})
}

func TestWorkspaceSweepUsesRecordedEngine(t *testing.T) {
	db, h := NewMockStore(t), NewMockHerdr(t)
	run := finishedWorkspaceRun()
	run.Set("engineer_engine", "claude")
	db.EXPECT().ListFinishedWorkspaceRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
	h.EXPECT().WorkspaceSnapshot().Return(&herdr.WorkspaceSnapshot{}, nil).Once()
	h.EXPECT().CloseBoundWorkspace(mock.Anything, mock.Anything, mock.Anything).Return("mismatch", "engine", nil).Once()
	db.EXPECT().RecordWorkspaceClose(fixtureMatch[*store.WatcherRun](run), mock.Anything).Return(fixtureAs[store.WatcherRun](run), nil).Once()
	SweepFinishedWorkspaces(db, nil, func(session, engine string) (Herdr, error) {
		require.Equal(t, "sushisoup", session)
		require.Equal(t, "claude", engine)
		return h, nil
	}, &bytes.Buffer{})
}

func TestWorkspaceIncompleteStoredIdentityIsMismatch(t *testing.T) {
	db := NewMockStore(t)
	run := finishedWorkspaceRun()
	run.Set("herdr_pane_id", nil)
	db.EXPECT().ListFinishedWorkspaceRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
	db.EXPECT().RecordWorkspaceClose(fixtureMatch[*store.WatcherRun](run), fixturePredicate[store.WorkspaceClose](func(m *pyjson.Object) bool { return m.Get("state") == "mismatch" })).Return(fixtureAs[store.WatcherRun](run), nil).Once()
	SweepFinishedWorkspaces(db, nil, func(string, string) (Herdr, error) {
		t.Fatal("invalid identity must not target herdr")
		return nil, nil
	}, &bytes.Buffer{})
}

func TestWorkspaceMismatchRechecked(t *testing.T) {
	for _, state := range []string{"absent", "closed", "mismatch"} {
		t.Run(state, func(t *testing.T) {
			db, h := NewMockStore(t), NewMockHerdr(t)
			run := finishedWorkspaceRun()
			marker := pyjson.O("state", "mismatch", "at", "previous", "reason", "previous mismatch")
			run.Set("metadata", pyjson.O("herdr_workspace_close", marker))
			snapshot := &herdr.WorkspaceSnapshot{}
			db.EXPECT().ListFinishedWorkspaceRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			h.EXPECT().WorkspaceSnapshot().Return(snapshot, nil).Once()
			h.EXPECT().CloseBoundWorkspace(mock.Anything, mock.Anything, snapshot).Return(state, "reason", nil).Once()
			if state != "mismatch" {
				db.EXPECT().RecordWorkspaceClose(fixtureMatch[*store.WatcherRun](run), fixturePredicate[store.WorkspaceClose](func(m *pyjson.Object) bool {
					return m.Get("state") == state
				})).Return(fixtureAs[store.WatcherRun](run), nil).Once()
			}
			var logs bytes.Buffer
			SweepFinishedWorkspaces(db, nil, func(string, string) (Herdr, error) { return h, nil }, &logs)
			require.Empty(t, logs.String())
			require.Same(t, marker, run.Get("metadata").(*pyjson.Object).Get("herdr_workspace_close"))
		})
	}
}
