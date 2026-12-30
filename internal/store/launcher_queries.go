package store

const supersededGeneration = "superseded_generation"

const launcherColumns = `repository_full_name,github_issue_number,status,runner_id,machine_id,pr_number,metadata,parent_branch,branch_name,locked_by,lease_until,worktree_basename,tmux_window,run_id::text,source_repository,approved_task`

var insertLauncherSQL = `
 INSERT INTO agent_runs (
   run_id, repository_full_name, github_issue_number, parent_branch, branch_name,
   status, runner_id, machine_id, locked_by, lease_until, worktree_basename,
   tmux_window, review_result_relative_path, metadata, source_repository, approved_task
 ) VALUES (@id, @repo, @issue, @parent, @branch, ` + transitionValue("NULL", "@status") + `,
   @runner, @machine, @locked_by, @lease_until, @worktree, @window,
   'tmp/review-result.json', @metadata, @source, @task)
 RETURNING ` + launcherColumns

const enqueueEventSQL = `SELECT 1 FROM run_events e WHERE e.agent_run_id=agent_runs.run_id
 AND e.kind='` + RunEventEnqueued + `'`

const firstClaimSQL = `SELECT h.recorded_at FROM run_status_history h
 WHERE h.agent_run_id=agent_runs.run_id AND h.previous_status IS DISTINCT FROM h.new_status
 AND h.new_status='claimed' AND h.event_kind<>'baseline' ORDER BY h.history_id LIMIT 1`

const launcherCandidateSQL = `SELECT ` + launcherColumns + `,
 EXISTS (` + enqueueEventSQL + `),
 EXISTS (` + firstClaimSQL + `)
 FROM agent_runs WHERE repository_full_name=ANY($1) ORDER BY updated_at ASC`

// recordedRunWorktreeSQL reads the assignment or historical planning path for ($1 run ID, $2 generation).
const recordedRunWorktreeSQL = `COALESCE((
    SELECT payload->>'path' FROM run_events WHERE agent_run_id=$1 AND generation=$2
    AND kind='` + RunEventWorktreeAssigned + `' ORDER BY event_id DESC LIMIT 1
), (
    SELECT input->>'worktree' FROM pm_step_executions WHERE agent_run_id=$1 AND run_generation=$2
    AND step_kind='planning' ORDER BY enqueued_at DESC LIMIT 1
), '')`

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
