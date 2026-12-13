package store

import (
	"context"
	"time"

	"github.com/uuta/sushisoup/internal/reviewprocess"
)

type ModelCallUsage struct {
	Source, ExecutionID, CallName  string
	Attempt                        int
	Engine, Model, Effort, Outcome string
	ObservedAt                     time.Time
	reviewprocess.Usage
}

// RecordModelCallUsage binds evidence to the execution's immutable generation,
// including late observations from failed attempts. Missing historical work
// records deliberately produce no row.
func (s *Store) RecordModelCallUsage(u ModelCallUsage) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.conn.Exec(ctx, `WITH execution AS (
        SELECT p.agent_run_id,p.run_generation FROM pm_step_executions p
        WHERE $1='pm' AND p.step_execution_id=$2
        UNION ALL
        SELECT r.agent_run_id,c.run_generation FROM review_executions r
        JOIN engineer_submissions c ON c.submission_id=r.candidate_submission_id
        WHERE $1='review' AND r.execution_id=$2
    ) INSERT INTO model_call_usage(work_record_id,run_generation,source,source_execution_id,call_name,attempt,
        engine,model,effort,input_fresh,cache_read,cache_write,output,reasoning,outcome,observed_at)
    SELECT w.id,e.run_generation,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14
    FROM execution e JOIN work_records w ON w.agent_run_id=e.agent_run_id
    ON CONFLICT DO NOTHING`, u.Source, u.ExecutionID, u.CallName, u.Attempt, u.Engine, u.Model, u.Effort, u.InputFresh, u.CacheRead, u.CacheWrite, u.Output, u.Reasoning, u.Outcome, u.ObservedAt)
	return err
}
