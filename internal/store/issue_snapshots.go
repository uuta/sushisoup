package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// IssueSnapshot is the issue evidence read at claim, independent of planning input.
type IssueSnapshot struct {
	Title, Body, State string
	Labels             []string
	LastEditedAt       *time.Time
}

// CanonicalIssuePayload owns the snapshot wire format. Capture time and claim
// identity are excluded so identical issue content has an identical digest.
func CanonicalIssuePayload(i IssueSnapshot) ([]byte, error) {
	return canonicalIssuePayload(i, func(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") })
}

func canonicalIssuePayload(i IssueSnapshot, normalize func(string) string) ([]byte, error) {
	labels := make([]string, len(i.Labels))
	for n, label := range i.Labels {
		labels[n] = normalize(label)
	}
	slices.Sort(labels)
	var edited any
	if i.LastEditedAt != nil {
		edited = i.LastEditedAt.UTC().Format(time.RFC3339Nano)
	}
	return CanonicalBytes(map[string]any{"title": normalize(i.Title), "body": normalize(i.Body), "labels": labels, "state": normalize(i.State), "last_edited_at": edited})
}

// RecordIssueSnapshot keeps one work record across generations. Neither table
// requires an agent_runs row; this sushisoup writer fences against the owned
// generation, even after watcher progress or completion during the issue read.
func (s *Store) RecordIssueSnapshot(ctx context.Context, expected LauncherRun, i IssueSnapshot) error {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	r, err := scanLauncher(tx.QueryRow(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE run_id=$1 FOR UPDATE", expected.ID))
	if err != nil {
		return err
	}
	if r.Generation() != expected.Generation() || r.Runner != s.Identity.Runner || r.Machine != s.Identity.Machine {
		return errors.New("snapshot requires the current owned claim generation")
	}
	encode := CanonicalIssuePayload
	if !r.HasWritableTaskIssue() {
		if err := r.readApproval(ctx, tx); err != nil {
			return err
		}
		i = r.Approval.snapshot()
		encode = func(snapshot IssueSnapshot) ([]byte, error) {
			return canonicalIssuePayload(snapshot, func(s string) string { return s })
		}
	}
	raw, err := encode(i)
	if err != nil {
		return err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	_, err = tx.Exec(ctx, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) VALUES ('sushisoup',$1,$2,$3) ON CONFLICT(agent_run_id) DO NOTHING`, r.Repo, r.Issue, r.ID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO issue_snapshots(work_record_id,run_generation,title,body,labels,state,last_edited_at,payload_sha256)
        SELECT w.id,$2,p->>'title',p->>'body',p->'labels',p->>'state',(p->>'last_edited_at')::timestamptz,$4
        FROM work_records w CROSS JOIN (SELECT $3::jsonb AS p) payload WHERE w.agent_run_id=$1
        ON CONFLICT(work_record_id,run_generation) DO NOTHING`, r.ID, r.Generation(), string(raw), hash)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
