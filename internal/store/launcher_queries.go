package store

const supersededGeneration = "superseded_generation"

const launcherColumns = `repository_full_name,github_issue_number,status,runner_id,machine_id,pr_number,metadata,parent_branch,branch_name,locked_by,lease_until,worktree_basename,tmux_window,run_id::text`

// acquireClaimSQL mirrors app.agent_runs.AgentRunsClient.acquire_claim.
var acquireClaimSQL = `
            WITH claimed AS (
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
                @review_result_relative_path,
                jsonb_build_object(
                    'ready_label_event', @ready_event::text,
                    'engineer_terminal_backend', 'herdr',
                    'review_backend', @review_backend::text,
                    'orchestration_mode', @orchestration_mode::text,
                    'orchestration_generation', @orchestration_generation::text
                )
            )
            ON CONFLICT (repository_full_name, github_issue_number) DO UPDATE
            SET parent_branch = CASE WHEN agent_runs.pr_number IS NOT NULL
                                     THEN agent_runs.parent_branch ELSE EXCLUDED.parent_branch END,
                branch_name = CASE WHEN agent_runs.pr_number IS NOT NULL
                                   THEN agent_runs.branch_name ELSE EXCLUDED.branch_name END,
                ` + transitionAssignment("agent_runs.status", `CASE WHEN agent_runs.pr_number IS NOT NULL
                              THEN 'pr_open' ELSE 'claimed' END`) + `,
                runner_id = EXCLUDED.runner_id,
                machine_id = EXCLUDED.machine_id,
                locked_by = EXCLUDED.locked_by,
                lease_until = EXCLUDED.lease_until,
                worktree_basename = EXCLUDED.worktree_basename,
                tmux_window = EXCLUDED.tmux_window,
                pm_pane = NULL,
                block_reason = NULL,
                review_result_relative_path = EXCLUDED.review_result_relative_path,
                metadata = agent_runs.metadata || jsonb_build_object(
                    'reclaimed', true,
                    'ready_label_event', CASE WHEN @ready_event::text <> ''
                        THEN @ready_event::text ELSE agent_runs.metadata->>'ready_label_event' END,
                    'orchestration_generation', @orchestration_generation::text
                )
            WHERE agent_runs.metadata->>'review_backend' = 'noninteractive'
              AND agent_runs.status = 'ready'
              AND agent_runs.metadata->>'orchestration_mode'
                    = EXCLUDED.metadata->>'orchestration_mode'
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
