package store

// getSQL ports AgentRunsClient.get_run; only bind syntax and selected columns differ.
const getSQL = `
            SELECT repository_full_name, github_issue_number, status, runner_id, machine_id, pr_number, metadata, run_id::text, source_repository
            FROM agent_runs
            WHERE run_id = @run_id
        `

// A manual cancellation holds projection for the cancelled run and for
// siblings still at their cancellation-time state. A sibling's independent
// change can project immediately and re-enable its normal periodic repair.
const projectionStateSQL = `jsonb_build_array(r.status, r.pr_number, r.metadata->>'orchestration_generation',
    r.metadata #> ARRAY['` + ProjectionKey + `','attention'])`

const manualCancellationJoin = `
    LEFT JOIN LATERAL (
      SELECT event.agent_run_id, event.payload->'projection_siblings' AS siblings, event.recorded_at
      FROM agent_runs cancelled JOIN run_events event ON event.agent_run_id=cancelled.run_id
        AND event.kind='` + RunEventCancelled + `'
        AND event.generation::text=cancelled.metadata->>'orchestration_generation'
      WHERE cancelled.repository_full_name=r.repository_full_name AND cancelled.github_issue_number=r.github_issue_number
        AND cancelled.source_repository='' AND cancelled.status='cancelled'
      ORDER BY event.event_id DESC LIMIT 1
    ) cancellation ON true
`

const projectionHeldSQL = `COALESCE(cancellation.agent_run_id=r.run_id OR (
    cancellation.siblings->(r.run_id::text) = ` + projectionStateSQL + `
    AND CASE WHEN pg_input_is_valid(r.metadata #>> ARRAY['` + ProjectionKey + `','last_reconciled_at'], 'timestamptz')
        THEN (r.metadata #>> ARRAY['` + ProjectionKey + `','last_reconciled_at'])::timestamptz <= cancellation.recorded_at
        ELSE true END
    ), false)`

const projectionColumns = `r.repository_full_name, r.github_issue_number, r.status, r.runner_id, r.machine_id,
    r.pr_number, r.metadata, r.run_id::text, r.source_repository, ` + projectionHeldSQL

const issueProjectionSQL = `
    SELECT ` + projectionColumns + `
    FROM agent_runs r ` + manualCancellationJoin + `
    WHERE r.repository_full_name = @repository_full_name AND r.github_issue_number = @github_issue_number AND r.source_repository = ''
`

const listSQL = `
            SELECT ` + projectionColumns + `
            FROM agent_runs r ` + manualCancellationJoin + `
            WHERE source_repository = ''
              AND repository_full_name = ANY(@repository_full_names)
              AND (@github_issue_number::int IS NULL OR github_issue_number = @github_issue_number)
              AND NOT ` + projectionHeldSQL + `
              AND (status NOT IN ('done', 'cancelled') OR
                metadata #> ARRAY[@projection_key, 'terminal_cleanup']::text[]
                IS DISTINCT FROM jsonb_build_object(
                  'status', status,
                  'generation', metadata->>'orchestration_generation'
                ))
              AND runner_id = @runner_id
              AND machine_id = @machine_id
              AND (
                metadata #>> ARRAY[
                  @projection_key, 'last_reconciled_status'
                ]::text[] IS DISTINCT FROM status
                OR metadata #>> ARRAY[
                  @projection_key, 'last_reconciled_generation'
                ]::text[] IS DISTINCT FROM metadata->>'orchestration_generation'
                OR COALESCE(metadata #> ARRAY[
                  @projection_key, 'last_reconciled_attention'
                ]::text[], 'null'::jsonb) IS DISTINCT FROM COALESCE(
                  metadata #> ARRAY[@projection_key, 'attention']::text[],
                  'null'::jsonb
                )
                OR CASE
                  WHEN pg_input_is_valid(metadata #>> ARRAY[
                    @projection_key, 'last_reconciled_at'
                  ]::text[], 'timestamptz')
                  THEN (metadata #>> ARRAY[
                    @projection_key, 'last_reconciled_at'
                  ]::text[])::timestamptz
                  ELSE '-infinity'::timestamptz
                END <= now() - interval '30 minutes'
              )
              AND CASE
                    WHEN pg_input_is_valid(
                      metadata #>> ARRAY[
                        @projection_key, 'next_attempt_at'
                      ]::text[],
                      'timestamptz'
                    )
                    THEN (metadata #>> ARRAY[
                      @projection_key, 'next_attempt_at'
                    ]::text[])::timestamptz
                    ELSE '-infinity'::timestamptz
                  END <= now()
            ORDER BY
              COALESCE(
                metadata #>> ARRAY[
                  @projection_key, 'last_attempted_at'
                ]::text[],
                metadata #>> ARRAY[
                  @projection_key, 'last_reconciled_at'
                ]::text[],
                ''
              ) ASC,
              updated_at ASC
            LIMIT @limit
        `

// reconciledSQL ports AgentRunsClient.mark_issue_label_projection_reconciled; only bind syntax and selected columns differ.
const reconciledSQL = `
            UPDATE agent_runs
            SET metadata = jsonb_set(
              metadata,
              ARRAY[@projection_key],
              (
                CASE
                  WHEN jsonb_typeof(metadata -> @projection_key) = 'object'
                  THEN metadata -> @projection_key
                  ELSE '{}'::jsonb
                END
              ) || jsonb_build_object(
                'last_reconciled_at', @reconciled_at::text,
                'last_reconciled_status', @expected_status::text,
                'last_reconciled_generation', @expected_generation::text,
                'last_reconciled_attention', metadata #> ARRAY[
                  @projection_key, 'attention'
                ]::text[],
                'last_attempted_at', @reconciled_at::text,
                'consecutive_failures', 0,
                'next_attempt_at', NULL,
                'terminal_cleanup', CASE
                  WHEN status IN ('done', 'cancelled')
                    AND status = @expected_status
                  THEN jsonb_build_object(
                    'status', status,
                    'generation', metadata->>'orchestration_generation'
                  )
                  ELSE NULL
                END
              ),
              true
            )
            WHERE run_id = @run_id
              AND (@expected_status::text IS NULL OR (
                status = @expected_status
                AND metadata->>'orchestration_generation'
                    IS NOT DISTINCT FROM @expected_generation::text
              ))
            RETURNING repository_full_name, github_issue_number, status, runner_id, machine_id, pr_number, metadata, run_id::text, source_repository
        `

// attemptedSQL ports AgentRunsClient.mark_issue_label_projection_attempted; only bind syntax and selected columns differ.
const attemptedSQL = `
            UPDATE agent_runs
            SET metadata = jsonb_set(
              metadata,
              ARRAY[@projection_key],
              (
                CASE
                  WHEN jsonb_typeof(metadata -> @projection_key) = 'object'
                  THEN metadata -> @projection_key
                  ELSE '{}'::jsonb
                END
              ) || jsonb_build_object(
                'last_attempted_at', @attempted_at::text,
                'consecutive_failures', @consecutive_failures::int,
                'next_attempt_at', @next_attempt_at::text
              ),
              true
            )
            WHERE run_id = @run_id
            RETURNING repository_full_name, github_issue_number, status, runner_id, machine_id, pr_number, metadata, run_id::text, source_repository
        `
