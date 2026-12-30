package store

const supersededGeneration = "superseded_generation"

const launcherColumns = `repository_full_name,github_issue_number,status,runner_id,machine_id,pr_number,metadata,parent_branch,branch_name,locked_by,lease_until,worktree_basename,tmux_window,run_id::text`

// A first claim and a command enqueue compete on the same unique issue key.
var insertLauncherSQL = `
 INSERT INTO agent_runs (
   repository_full_name, github_issue_number, parent_branch, branch_name,
   status, runner_id, machine_id, locked_by, lease_until, worktree_basename,
   tmux_window, review_result_relative_path, metadata
 ) VALUES (@repo, @issue, @parent, @branch, ` + transitionValue("NULL", "@status") + `,
   @runner, @machine, @locked_by, @lease_until, @worktree, @window,
   'tmp/review-result.json', @metadata)
 ON CONFLICT (repository_full_name, github_issue_number) DO NOTHING
 RETURNING ` + launcherColumns

const enqueueEventSQL = `SELECT 1 FROM run_events e WHERE e.agent_run_id=agent_runs.run_id
 AND e.kind='` + RunEventEnqueued + `'`

const firstClaimSQL = `SELECT h.recorded_at FROM run_status_history h
 WHERE h.agent_run_id=agent_runs.run_id AND h.previous_status IS DISTINCT FROM h.new_status
 AND h.new_status='claimed' AND h.event_kind<>'baseline' ORDER BY h.history_id LIMIT 1`

// A planning step proves that workspace preparation completed in some
// generation. An earlier claim or snapshot alone cannot authorize reuse.
const launcherCandidateSQL = `SELECT ` + launcherColumns + `,
 EXISTS (` + enqueueEventSQL + `),
 EXISTS (` + firstClaimSQL + `),
 EXISTS (SELECT 1 FROM run_events e WHERE e.agent_run_id=agent_runs.run_id
   AND e.kind='` + RunEventEnqueued + `' AND e.payload->'alternate_base'='true'::jsonb)
   AND NOT EXISTS (SELECT 1 FROM pm_step_executions p WHERE p.agent_run_id=agent_runs.run_id AND p.step_kind='planning')
 FROM agent_runs WHERE repository_full_name=ANY($1) ORDER BY updated_at ASC`

var claimReadySQL = `
 WITH claimed AS (
   UPDATE agent_runs SET
     ` + transitionAssignment("agent_runs.status", "CASE WHEN pr_number IS NULL THEN 'claimed' ELSE 'pr_open' END") + `,
     runner_id=@runner, machine_id=@machine, locked_by=@locked_by, lease_until=@lease_until,
     pm_pane=NULL, block_reason=NULL,
     metadata=metadata || jsonb_build_object('orchestration_generation', @generation::text)
       || CASE WHEN @reclaim::boolean THEN jsonb_build_object('reclaimed', true) ELSE '{}'::jsonb END
       || CASE WHEN @ready_event::text <> '' THEN jsonb_build_object('ready_label_event', @ready_event::text) ELSE '{}'::jsonb END
   WHERE run_id=@id AND status='ready'
     AND metadata->>'review_backend'='noninteractive'
     AND metadata->>'orchestration_mode'='finite_steps'
     AND metadata->>'orchestration_generation'=@expected_generation
     AND (@reclaim::boolean OR NOT EXISTS (` + firstClaimSQL + `))
   RETURNING *
 ), fenced_planning AS (
   UPDATE pm_step_executions p
   SET state='failed', owner_token=NULL, error_code='` + supersededGeneration + `', completed_at=now()
   FROM claimed c
   WHERE p.agent_run_id=c.run_id AND p.step_kind='planning'
     AND p.run_generation::text<>c.metadata->>'orchestration_generation'
     AND p.effect_state='pending' AND p.state IN ('queued', 'running')
 )
 SELECT ` + launcherColumns + ` FROM claimed
`
