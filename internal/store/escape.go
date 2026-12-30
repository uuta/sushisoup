package store

import (
	"context"
	"time"
)

type EscapeRecord struct {
	WorkRecordID, Repo, BaseBranch, MergeCommitSHA, SourceRepository string
	Issue, PR                                                        int
	LandingSHAs                                                      []string
	MergedAt, WindowEndsAt                                           time.Time
}
type EscapeObservation struct {
	Kind              string
	EvidenceURL       string
	EvidenceCommitSHA *string
}

// EscapeRecords includes producer-neutral work and completed runs. Workflow
// status and agent ownership have no bearing on post-merge evidence.
func (s *Store) EscapeRecords(ctx context.Context, repos []string) ([]EscapeRecord, error) {
	rows, err := s.conn.Query(ctx, `SELECT m.work_record_id::text,w.repository,w.issue_number,w.pr_number,m.base_branch,m.merge_commit_sha,m.landing_shas,m.merged_at,m.window_ends_at,COALESCE(r.source_repository,'')
 FROM merge_records m JOIN work_records w ON w.id=m.work_record_id
 LEFT JOIN agent_runs r ON r.run_id=w.agent_run_id
 WHERE m.window_closed_at IS NULL AND w.repository=ANY($1) ORDER BY m.merged_at,m.work_record_id`, repos)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EscapeRecord
	for rows.Next() {
		var r EscapeRecord
		if err := rows.Scan(&r.WorkRecordID, &r.Repo, &r.Issue, &r.PR, &r.BaseBranch, &r.MergeCommitSHA, &r.LandingSHAs, &r.MergedAt, &r.WindowEndsAt, &r.SourceRepository); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveEscapePass serializes concurrent passes and atomically writes evidence and
// closes the window. A pass that lost the race to closure cannot append evidence.
func (s *Store) SaveEscapePass(ctx context.Context, id string, observed time.Time, observations []EscapeObservation) error {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var ends time.Time
	var closed *time.Time
	if err = tx.QueryRow(ctx, `SELECT window_ends_at,window_closed_at FROM merge_records WHERE work_record_id=$1 FOR UPDATE`, id).Scan(&ends, &closed); err != nil {
		return err
	}
	if closed != nil {
		return nil
	}
	for _, o := range observations {
		_, err = tx.Exec(ctx, `INSERT INTO escape_observations(work_record_id,kind,observed_at,evidence_url,evidence_commit_sha) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, id, o.Kind, observed, o.EvidenceURL, o.EvidenceCommitSHA)
		if err != nil {
			return err
		}
	}
	if !observed.Before(ends) {
		if _, err = tx.Exec(ctx, `UPDATE merge_records SET window_closed_at=$2 WHERE work_record_id=$1`, id, observed); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
