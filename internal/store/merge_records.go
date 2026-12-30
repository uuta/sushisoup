package store

import (
	"context"
	"encoding/json"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// recordMerge runs under the run lock and in the completion transaction. Runs
// created before claim evidence was introduced retain their historical behavior.
func recordMerge(tx reviewDB, runID string, facts *MergeObservation) error {
	ctx := context.Background()
	row, err := reviewTyped[struct {
		gh.TaskSource
		ID string `json:"id"`
	}](tx, `SELECT w.id,r.source_repository FROM work_records w JOIN agent_runs r ON r.run_id=w.agent_run_id WHERE w.agent_run_id=$1 FOR UPDATE OF w`, runID)
	if err != nil || row == nil {
		return err
	}
	id := row.ID
	if facts == nil {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "merge facts unavailable; retry observation")
	}
	for _, fact := range []struct{ key, value string }{
		{"merged_at", facts.MergedAt}, {"merge_commit_sha", facts.MergeCommitSHA}, {"merge_method", facts.MergeMethod},
		{"base_branch", facts.BaseBranch}, {"base_sha", facts.BaseSHA}, {"head_sha", facts.HeadSHA}, {"observed_at", facts.ObservedAt},
	} {
		if fact.value == "" {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "missing merge fact: "+fact.key)
		}
	}
	if facts.PRNumber == nil || facts.PRNumber.Sign() == 0 {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "missing merge fact: pr_number")
	}
	// External tasks have no work issue for post-merge escape observation.
	raw, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO merge_records(work_record_id,merged_at,merged_by,merge_commit_sha,landing_shas,merge_method,base_branch,observed_at,window_ends_at,window_closed_at)
 SELECT $1,(p->>'merged_at')::timestamptz,p->>'merged_by',p->>'merge_commit_sha',
 ARRAY(SELECT jsonb_array_elements_text(p->'landing_shas')),p->>'merge_method',p->>'base_branch',(p->>'observed_at')::timestamptz,
 (p->>'merged_at')::timestamptz + interval '168 hours',
 CASE WHEN $3::boolean THEN (p->>'observed_at')::timestamptz END
 FROM (SELECT $2::jsonb p) facts`, id, raw, !row.HasWritableIssue())
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE work_records SET pr_number=(p->>'pr_number')::integer,base_sha=p->>'base_sha',head_sha=p->>'head_sha'
 FROM (SELECT $2::jsonb p) facts WHERE id=$1`, id, raw)
	return err
}
