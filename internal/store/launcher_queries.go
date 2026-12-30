package store

const supersededGeneration = "superseded_generation"

const launcherColumns = `repository_full_name,github_issue_number,status,runner_id,machine_id,pr_number,metadata,parent_branch,branch_name,locked_by,lease_until,worktree_basename,tmux_window,run_id::text`

var insertLauncherRunSQL = `
            INSERT INTO agent_runs (
                repository_full_name, github_issue_number, parent_branch,
                branch_name, status, runner_id, machine_id, locked_by,
                lease_until, worktree_basename, tmux_window,
                review_result_relative_path, metadata
            ) VALUES (
                @repository_full_name, @github_issue_number,
                @parent_branch, @branch_name, ` + transitionValue("NULL", "@status") + `,
                @runner_id, @machine_id, @locked_by,
                @lease_until, @worktree_basename, @tmux_window,
                'tmp/review-result.json',
                @metadata::jsonb || jsonb_build_object('ready_label_event', @ready_event::text)
            )
            ON CONFLICT (repository_full_name, github_issue_number) DO NOTHING
            RETURNING ` + launcherColumns

// Both launch preparation and the watcher distinguish command-queued rows
// from historical rows that might have incomplete transition history.
const runEnqueuedSQL = `EXISTS (SELECT 1 FROM run_events e
    WHERE e.agent_run_id=agent_runs.run_id AND e.kind='` + RunEventEnqueued + `')`

const firstClaimTimeSQL = `(SELECT min(h.recorded_at) FROM run_status_history h
    WHERE h.agent_run_id=agent_runs.run_id AND h.new_status='claimed'
      AND h.event_kind IN ('transition','reclaim') AND h.previous_status IS DISTINCT FROM h.new_status)`

var claimReadySQL = `
            WITH claimed AS (
            UPDATE agent_runs
            SET ` + transitionAssignment("agent_runs.status", `CASE WHEN agent_runs.pr_number IS NOT NULL
                              THEN 'pr_open' ELSE 'claimed' END`) + `,
                runner_id = @runner_id,
                machine_id = @machine_id,
                locked_by = @locked_by,
                lease_until = @lease_until,
                pm_pane = NULL,
                block_reason = NULL,
                review_result_relative_path = 'tmp/review-result.json',
                metadata = agent_runs.metadata || jsonb_build_object(
                    'ready_label_event', CASE WHEN @ready_event::text <> ''
                        THEN @ready_event::text ELSE agent_runs.metadata->>'ready_label_event' END,
                    'orchestration_generation', @orchestration_generation::text
                ) || CASE WHEN @first_start::boolean THEN '{}'::jsonb ELSE '{"reclaimed":true}'::jsonb END
            WHERE agent_runs.run_id = @run_id
              AND agent_runs.status = 'ready'
              AND agent_runs.metadata->>'review_backend' = 'noninteractive'
              AND agent_runs.metadata->>'orchestration_mode' = 'finite_steps'
              AND agent_runs.metadata->>'orchestration_generation' = @observed_generation
            RETURNING *
            ), fenced_planning AS (
                UPDATE pm_step_executions s
                SET state = 'failed', owner_token = NULL,
                    error_code = '` + supersededGeneration + `', completed_at = now()
                FROM claimed c
                WHERE s.agent_run_id = c.run_id
                  AND s.step_kind = 'planning'
                  AND s.run_generation::text
                        <> c.metadata->>'orchestration_generation'
                  AND s.effect_state = 'pending'
                  AND s.state IN ('queued', 'running')
                RETURNING s.step_execution_id
            )
            SELECT ` + launcherColumns + ` FROM claimed
        `
