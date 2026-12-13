package cleanup

import (
	"fmt"
	"io"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/store"
)

// Store owns the completed-run sweep queries and writes.
type Store interface {
	ListFinishedWorkspaceRuns() ([]*store.WatcherRun, error)
	RecordWorkspaceClose(*store.WatcherRun, store.WorkspaceClose) (*store.WatcherRun, error)
	ListWorktreeCleanupRuns() ([]*store.WatcherRun, error)
	CleanupFinishedWorktree(*store.WatcherRun, func(*store.WatcherRun) (store.WorktreeCleanup, func() store.WorktreeCleanup)) error
}

var _ Store = (*store.Store)(nil)

// Herdr inspects and closes workspaces using the recorded Engineer identity.
type Herdr interface {
	WorkspaceSnapshot() (*herdr.WorkspaceSnapshot, error)
	CloseBoundWorkspace(herdr.SessionIdentity, string, *herdr.WorkspaceSnapshot) (string, string, error)
}

// SweepFinishedWorkspaces is best effort and runs after merge and PR work.
// All snapshots are acquired before any close or marker write.
func SweepFinishedWorkspaces(db Store, repos map[string]config.Repository, factory func(string, string) (Herdr, error), stderr io.Writer) {
	warn := func(err error) { fmt.Fprintf(stderr, "WARN: finished workspace sweep: %s\n", watcherrors.Class(err)) }
	rows, err := db.ListFinishedWorkspaceRuns()
	if err != nil {
		warn(err)
		return
	}
	snapshots := map[string]*herdr.WorkspaceSnapshot{}
	gateways := map[*store.WatcherRun]Herdr{}
	identities := map[*store.WatcherRun]herdr.SessionIdentity{}
	for _, run := range rows {
		id, err := run.Binding.Identity()
		if err != nil {
			continue
		}
		gateway, err := factory(id.Session, run.EngineerPolicy()[0])
		if err != nil {
			warn(err)
			return
		}
		session := id.Session
		if snapshots[session] == nil {
			snapshot, err := gateway.WorkspaceSnapshot()
			if err != nil {
				warn(err)
				return
			}
			snapshots[session] = snapshot
		}
		gateways[run], identities[run] = gateway, id
	}
	for _, run := range rows {
		gateway := gateways[run]
		if run.WorkspaceID == nil || *run.WorkspaceID == "" {
			continue
		}
		state, reason := "mismatch", "incomplete or invalid stored Herdr identity"
		if gateway != nil {
			id := identities[run]
			state, reason, err = gateway.CloseBoundWorkspace(id, ResolveWorktree(run, repos), snapshots[id.Session])
			if err != nil {
				warn(err)
				continue
			}
		}
		if state == "mismatch" && workspaceCloseState(run) == "mismatch" {
			continue
		}
		marker := store.WorkspaceClose{State: state, At: store.PythonTimestamp(time.Now()), WorkspaceID: *run.WorkspaceID, Reason: reason}
		row, err := db.RecordWorkspaceClose(run, marker)
		if err != nil {
			warn(err)
			continue
		}
		if row != nil && state == "mismatch" {
			fmt.Fprintf(stderr, "WARN: finished workspace mismatch %s#%d: %s\n", run.Repository, run.Issue, reason)
		}
	}
}
