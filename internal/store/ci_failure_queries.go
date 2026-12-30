package store

// SQL ported from the matching app.agent_runs methods; only binds and row shape differ.

const ciUpsertSQL = `
            INSERT INTO required_check_failures (
                agent_run_id, failure_key, pr_number, head_sha, check_name,
                check_url, check_state, check_bucket, workflow_name, evidence
            )
            SELECT run_id, $1, $2, $3,
                   $4, $5, $6,
                   $7, $8, $9::jsonb
            FROM agent_runs
            WHERE run_id=$10
            ON CONFLICT ON CONSTRAINT required_check_failures_pkey DO UPDATE
            SET check_state = EXCLUDED.check_state,
                check_bucket = EXCLUDED.check_bucket,
                workflow_name = EXCLUDED.workflow_name,
                evidence = EXCLUDED.evidence,
                last_seen_at = now()
            RETURNING *
        `

const ciObsoleteSQL = `
            UPDATE required_check_failures AS cf
            SET classification = COALESCE(cf.classification, 'obsolete'),
                decision_summary = COALESCE(
                    cf.decision_summary,
                    'Observed head was superseded before remediation'
                ),
                decision_refs = CASE
                    WHEN jsonb_array_length(cf.decision_refs) = 0
                    THEN jsonb_build_array(
                        'PR #' || cf.pr_number::text || ' current head ' || $1
                    )
                    ELSE cf.decision_refs
                END,
                resolution_status = 'obsolete',
                resolved_at = COALESCE(cf.resolved_at, now())
            FROM agent_runs AS ar
            WHERE cf.agent_run_id = ar.run_id
              AND ar.run_id=$2
              AND cf.pr_number = $3
              AND cf.head_sha <> $1
              AND cf.resolution_status <> 'obsolete'
            RETURNING cf.*
        `

const ciHandoffSQL = `
            UPDATE required_check_failures AS cf
            SET handoff_attempts = cf.handoff_attempts + CASE WHEN $1 THEN 0 ELSE 1 END,
                handed_off_at = CASE
                    WHEN $1 THEN COALESCE(cf.handed_off_at, now())
                    ELSE cf.handed_off_at
                END
            FROM agent_runs AS ar
            WHERE cf.agent_run_id = ar.run_id
              AND ar.run_id=$2
              AND cf.failure_key = $3
            RETURNING cf.*
        `

const ciBeginSQL = `
            WITH updated_run AS (
                UPDATE agent_runs AS ar
                SET {counter} = {counter} + 1
                WHERE ar.run_id=$1
                  AND ar.{counter} < $2
                  AND (
                      SELECT count(*) FROM required_check_failures AS cf
                      WHERE cf.agent_run_id = ar.run_id
                        AND cf.failure_key = ANY($3)
                        AND cf.classification = $4
                        AND cf.resolution_status = 'classified'
                  ) = $5
                RETURNING *
            ), updated_failures AS (
                UPDATE required_check_failures AS cf
                SET attempt_count = cf.attempt_count + 1,
                    resolution_status = $6
                FROM updated_run AS ur
                WHERE cf.agent_run_id = (
                    SELECT run_id FROM agent_runs
                    WHERE run_id=$1
                )
                  AND cf.failure_key = ANY($3)
                RETURNING cf.failure_key
            )
            SELECT row_to_json(updated_run) FROM updated_run
        `

var ciRecordUnavailableSQL = `
            WITH locked_run AS (
                SELECT run_id, metadata,
                       CASE
                           WHEN metadata #>> $1::text[] ~ '^[0-9]+$'
                            AND length(metadata #>> $1::text[]) <= 9
                           THEN (metadata #>> $1::text[])::integer + 1
                           ELSE 1
                       END AS next_attempts
                FROM agent_runs
                WHERE run_id=$2
                  AND status = $3
                FOR UPDATE
            ), updated_map AS (
                SELECT run_id, next_attempts,
                       CASE
                           WHEN jsonb_typeof(
                               metadata -> $4::text
                           ) = 'object'
                           THEN metadata -> $4::text
                           ELSE '{}'::jsonb
                       END || jsonb_build_object(
                           $5::text,
                           jsonb_build_object(
                               'pr_number', $6::integer,
                               'head_sha', $7::text,
                               'actions_run_id', $8::text,
                               'attempts', next_attempts,
                               'last_error', $9::text
                           )
                       ) AS episodes
                FROM locked_run
            ), valid_entries AS (
                SELECT updated_map.run_id, updated_map.next_attempts,
                       entry.key, entry.value,
                       (
                           entry.value ->> 'pr_number' = $6::text
                           AND lower(entry.value ->> 'head_sha') =
                               lower($7::text)
                       ) AS is_live,
                       (entry.value ->> 'attempts')::integer AS attempts
                FROM updated_map
                CROSS JOIN LATERAL jsonb_each(updated_map.episodes)
                    AS entry(key, value)
                WHERE jsonb_typeof(entry.value) = 'object'
        AND jsonb_typeof(entry.value -> 'pr_number') = 'number'
        AND (entry.value ->> 'pr_number') ~ '^[1-9][0-9]*$'
        AND jsonb_typeof(entry.value -> 'head_sha') = 'string'
        AND (entry.value ->> 'head_sha') ~ '^[0-9A-Fa-f]{7,64}$'
        AND jsonb_typeof(entry.value -> 'actions_run_id') = 'string'
        AND (entry.value ->> 'actions_run_id') ~ '^[1-9][0-9]*$'
        AND jsonb_typeof(entry.value -> 'attempts') = 'number'
        AND (entry.value ->> 'attempts') ~ '^[0-9]+$'
        AND length(entry.value ->> 'attempts') <= 9
        AND jsonb_typeof(entry.value -> 'last_error') = 'string'
        AND entry.key = (
            (entry.value ->> 'pr_number') || ':' ||
            lower(entry.value ->> 'head_sha') || ':' ||
            (entry.value ->> 'actions_run_id')
        )
            ), ranked AS (
                SELECT *,
                       row_number() OVER (
                           PARTITION BY is_live
                           ORDER BY attempts DESC, key
                       ) AS priority_index
                FROM valid_entries
            ), stats AS (
                SELECT updated_map.run_id, updated_map.next_attempts,
                       count(valid_entries.key) FILTER (
                           WHERE valid_entries.is_live
                       ) AS live_count
                FROM updated_map
                LEFT JOIN valid_entries USING (run_id, next_attempts)
                GROUP BY updated_map.run_id, updated_map.next_attempts
            ), retained AS (
                SELECT ranked.key, ranked.value
                FROM ranked, stats
                WHERE ranked.is_live
                   OR ranked.priority_index <= GREATEST(
                       $10::integer - stats.live_count, 0
                   )
            ), bounded_map AS (
                SELECT stats.run_id, stats.next_attempts, stats.live_count,
                       COALESCE(
                           jsonb_object_agg(
                               retained.key, retained.value ORDER BY retained.key
                           ) FILTER (WHERE retained.key IS NOT NULL),
                           '{}'::jsonb
                       ) AS episodes
                FROM stats
                LEFT JOIN retained ON true
                GROUP BY stats.run_id, stats.next_attempts, stats.live_count
            )
            UPDATE agent_runs AS ar
            SET metadata = jsonb_set(
                    ar.metadata || $11::jsonb,
                    ARRAY[$4::text],
                    bounded_map.episodes,
                    true
                ),
                ` + transitionAssignment("ar.status", `CASE
                    WHEN bounded_map.live_count > $10::integer
                      OR bounded_map.next_attempts >= $12::integer
                    THEN 'blocked'
                    ELSE ar.status
                END`) + `,
                block_reason = CASE
                    WHEN bounded_map.live_count > $10::integer
                    THEN 'Required CI retry validation has '
                        || bounded_map.live_count::text
                        || ' live episodes for PR #' || $6::text
                        || ' head ' || $7::text
                        || ', exceeding the retained-entry cap of '
                        || $10::text
                        || '; reduce or consolidate current Actions runs, '
                        || 'then re-enqueue the issue'
                    WHEN bounded_map.next_attempts >= $12::integer
                    THEN $13::text
                    ELSE ar.block_reason
                END,
                locked_by = CASE
                    WHEN bounded_map.live_count > $10::integer
                      OR bounded_map.next_attempts >= $12::integer
                    THEN NULL
                    ELSE ar.locked_by
                END,
                lease_until = CASE
                    WHEN bounded_map.live_count > $10::integer
                      OR bounded_map.next_attempts >= $12::integer
                    THEN NULL
                    ELSE ar.lease_until
                END
            FROM bounded_map
            WHERE ar.run_id = bounded_map.run_id
            RETURNING ar.*
        `

const ciClearUnavailableSQL = `
            UPDATE agent_runs
            SET metadata = jsonb_set(
                metadata,
                ARRAY[$1::text],
                CASE
                    WHEN jsonb_typeof(metadata -> $1::text) = 'object'
                    THEN (metadata -> $1::text) - $2::text
                    ELSE '{}'::jsonb
                END,
                true
            )
            WHERE run_id=$3
            RETURNING *
        `

var ciPruneUnavailableSQL = `
            WITH locked_run AS (
                SELECT run_id, metadata
                FROM agent_runs
                WHERE run_id=$1
                  AND status = $2
                FOR UPDATE
            ), valid_entries AS (
                SELECT entry.key, entry.value,
                       (
                           entry.value ->> 'pr_number' = $3::text
                           AND lower(entry.value ->> 'head_sha') =
                               lower($4::text)
                           AND entry.value ->> 'actions_run_id' = ANY(
                               $5::text[]
                           )
                       ) AS is_live,
                       (entry.value ->> 'attempts')::integer AS attempts
                FROM locked_run
                CROSS JOIN LATERAL jsonb_each(
                    CASE
                        WHEN jsonb_typeof(
                            locked_run.metadata -> $6::text
                        ) = 'object'
                        THEN locked_run.metadata -> $6::text
                        ELSE '{}'::jsonb
                    END
                ) AS entry(key, value)
                WHERE jsonb_typeof(entry.value) = 'object'
        AND jsonb_typeof(entry.value -> 'pr_number') = 'number'
        AND (entry.value ->> 'pr_number') ~ '^[1-9][0-9]*$'
        AND jsonb_typeof(entry.value -> 'head_sha') = 'string'
        AND (entry.value ->> 'head_sha') ~ '^[0-9A-Fa-f]{7,64}$'
        AND jsonb_typeof(entry.value -> 'actions_run_id') = 'string'
        AND (entry.value ->> 'actions_run_id') ~ '^[1-9][0-9]*$'
        AND jsonb_typeof(entry.value -> 'attempts') = 'number'
        AND (entry.value ->> 'attempts') ~ '^[0-9]+$'
        AND length(entry.value ->> 'attempts') <= 9
        AND jsonb_typeof(entry.value -> 'last_error') = 'string'
        AND entry.key = (
            (entry.value ->> 'pr_number') || ':' ||
            lower(entry.value ->> 'head_sha') || ':' ||
            (entry.value ->> 'actions_run_id')
        )
                  AND (
                      entry.value ->> 'pr_number' <> $3::text
                      OR (
                          lower(entry.value ->> 'head_sha') =
                              lower($4::text)
                          AND entry.value ->> 'actions_run_id' = ANY(
                              $5::text[]
                          )
                      )
                  )
            ), ranked AS (
                SELECT *,
                       row_number() OVER (
                           PARTITION BY is_live
                           ORDER BY attempts DESC, key
                       ) AS priority_index
                FROM valid_entries
            ), stats AS (
                SELECT count(*) FILTER (WHERE is_live) AS live_count
                FROM valid_entries
            ), retained AS (
                SELECT ranked.key, ranked.value
                FROM ranked, stats
                WHERE ranked.is_live
                   OR ranked.priority_index <= GREATEST(
                       $7::integer - stats.live_count, 0
                   )
            ), rebuilt AS (
                SELECT COALESCE(
                    jsonb_object_agg(
                        key, value ORDER BY key
                    ) FILTER (WHERE key IS NOT NULL),
                    '{}'::jsonb
                ) AS episodes, stats.live_count
                FROM stats
                LEFT JOIN retained ON true
                GROUP BY stats.live_count
            )
            UPDATE agent_runs AS ar
            SET metadata = jsonb_set(
                ar.metadata,
                ARRAY[$6::text],
                rebuilt.episodes,
                true
            ),
                ` + transitionAssignment("ar.status", `CASE
                    WHEN rebuilt.live_count > $7::integer
                    THEN 'blocked'
                    ELSE ar.status
                END`) + `,
                block_reason = CASE
                    WHEN rebuilt.live_count > $7::integer
                    THEN 'Required CI retry validation has '
                        || rebuilt.live_count::text
                        || ' live episodes for PR #' || $3::text
                        || ' head ' || $4::text
                        || ', exceeding the retained-entry cap of '
                        || $7::text
                        || '; reduce or consolidate current Actions runs, '
                        || 'then re-enqueue the issue'
                    ELSE ar.block_reason
                END,
                locked_by = CASE
                    WHEN rebuilt.live_count > $7::integer
                    THEN NULL
                    ELSE ar.locked_by
                END,
                lease_until = CASE
                    WHEN rebuilt.live_count > $7::integer
                    THEN NULL
                    ELSE ar.lease_until
                END
            FROM locked_run, rebuilt
            WHERE ar.run_id = locked_run.run_id
            RETURNING ar.*
        `
