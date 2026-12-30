package store

// SQL from app.agent_runs, preserving statement/CASE order and column lists.

// app.agent_runs.upsert_review_comment.
const reviewCommentUpsertSQL = `
            INSERT INTO review_comments (
                agent_run_id, github_comment_id, body_hash, pr_number, source,
                watcher_verdict, initial_watcher_verdict,
                original_body, original_path, original_line,
                original_commit_sha, original_created_at, last_seen_at
            )
            SELECT run_id, @github_comment_id, @body_hash, @pr_number,
                   @source, @watcher_verdict, @watcher_verdict,
                   @original_body,
                   @original_path, @original_line, @original_commit_sha,
                   @original_created_at,
                   now()
            FROM agent_runs
            WHERE repository_full_name = @repository_full_name
              AND github_issue_number = @github_issue_number
            ON CONFLICT ON CONSTRAINT review_comments_pkey DO UPDATE
            SET pr_number = EXCLUDED.pr_number,
                source = EXCLUDED.source,
                watcher_verdict = EXCLUDED.watcher_verdict,
                original_body = EXCLUDED.original_body,
                original_path = EXCLUDED.original_path,
                original_line = EXCLUDED.original_line,
                original_commit_sha = COALESCE(
                    EXCLUDED.original_commit_sha,
                    review_comments.original_commit_sha
                ),
                original_created_at = COALESCE(
                    EXCLUDED.original_created_at,
                    review_comments.original_created_at
                ),
                -- An active invalid/optional decision cannot coexist with the
                -- unresolved state required below. Archive the pre-006 value
                -- instead of erasing it, then clear only the active decision so
                -- the existing validation constraint and partition apply.
                superseded_pm_decision = CASE
                    WHEN
            review_comments.resolution_status = 'rejected'
            AND review_comments.initial_watcher_verdict = 'needs_pm_validation'
            AND review_comments.source = 'inline_review'
            AND COALESCE(
                btrim(review_comments.rejection_reply_author_login), ''
            ) = ''

                    THEN COALESCE(
                        review_comments.superseded_pm_decision,
                        review_comments.pm_decision
                    )
                    ELSE review_comments.superseded_pm_decision
                END,
                pm_decision = CASE
                    WHEN
            review_comments.resolution_status = 'rejected'
            AND review_comments.initial_watcher_verdict = 'needs_pm_validation'
            AND review_comments.source = 'inline_review'
            AND COALESCE(
                btrim(review_comments.rejection_reply_author_login), ''
            ) = ''

                    THEN NULL
                    ELSE review_comments.pm_decision
                END,
                -- Normalize the narrow illegal shapes this row can already be
                -- in. In addition to the pre-004 blocking rejection, migration
                -- 006 deliberately preserved pre-006 inline PM-validation
                -- rejections without authenticated actor evidence. NOT VALID
                -- skips the migration scan but PostgreSQL checks the row on
                -- this ordinary watcher UPDATE.
                -- A pre-004 row may hold resolution_status='rejected' on a
                -- blocking verdict. Refreshing watcher_verdict above rewrites
                -- such a row, and Postgres enforces
                -- review_comments_blocking_not_rejectable_check on every UPDATE
                -- (NOT VALID only skips the initial full-table scan), so leaving
                -- resolution_status alone aborts this statement -- and the
                -- CheckViolation escapes reconcile_pr_run, killing the whole
                -- watcher pass for EVERY run, every 300s, forever.
                --
                -- Reverting either shape to 'unresolved' is also the
                -- semantically right answer, not just constraint appeasement:
                -- a rejection that does not satisfy the current contract is not
                -- a resolution. Evidence columns and the archived decision are
                -- preserved so the prior action remains auditable while the
                -- watcher routes it through fail-closed validation.
                --
                -- Deliberately narrow: every other PM-owned column, and every
                -- other resolution_status (including a legitimate 'rejected' on a
                -- non-blocking verdict), is preserved exactly as before.
                resolution_status = CASE
                    WHEN review_comments.resolution_status = 'rejected'
                         AND (
                             EXCLUDED.watcher_verdict = ANY(@blocking_verdicts)
                             OR (
            review_comments.resolution_status = 'rejected'
            AND review_comments.initial_watcher_verdict = 'needs_pm_validation'
            AND review_comments.source = 'inline_review'
            AND COALESCE(
                btrim(review_comments.rejection_reply_author_login), ''
            ) = ''
        )
                         )
                    THEN 'unresolved'
                    ELSE review_comments.resolution_status
                END,
                -- 003's review_comments_resolved_at_check requires
                -- unresolved <=> resolved_at IS NULL, so both must move together.
                resolved_at = CASE
                    WHEN review_comments.resolution_status = 'rejected'
                         AND (
                             EXCLUDED.watcher_verdict = ANY(@blocking_verdicts)
                             OR (
            review_comments.resolution_status = 'rejected'
            AND review_comments.initial_watcher_verdict = 'needs_pm_validation'
            AND review_comments.source = 'inline_review'
            AND COALESCE(
                btrim(review_comments.rejection_reply_author_login), ''
            ) = ''
        )
                         )
                    THEN NULL
                    ELSE review_comments.resolved_at
                END,
                last_seen_at = now()
            RETURNING agent_run_id, github_comment_id, body_hash, comment_key, pr_number, source, watcher_verdict, initial_watcher_verdict, pm_decision, superseded_pm_decision, resolution_status, original_body, original_path, original_line, original_commit_sha, original_created_at, handed_off_at, resolved_at, addressed_by_commit_sha, verification_summary, verification_refs, user_question, user_question_reply_id, runner_reply_ids, rejection_reply_id, rejection_reply_body_hash, rejection_reply_author_login, first_seen_at, last_seen_at
        `

// app.agent_runs.get_review_comment.
const reviewCommentGetSQL = `
            SELECT rc.agent_run_id, rc.github_comment_id, rc.body_hash, rc.comment_key, rc.pr_number, rc.source, rc.watcher_verdict, rc.initial_watcher_verdict, rc.pm_decision, rc.superseded_pm_decision, rc.resolution_status, rc.original_body, rc.original_path, rc.original_line, rc.original_commit_sha, rc.original_created_at, rc.handed_off_at, rc.resolved_at, rc.addressed_by_commit_sha, rc.verification_summary, rc.verification_refs, rc.user_question, rc.user_question_reply_id, rc.runner_reply_ids, rc.rejection_reply_id, rc.rejection_reply_body_hash, rc.rejection_reply_author_login, rc.first_seen_at, rc.last_seen_at
            FROM review_comments AS rc
            JOIN agent_runs AS ar ON ar.run_id = rc.agent_run_id
            WHERE ar.repository_full_name = @repository_full_name
              AND ar.github_issue_number = @github_issue_number
              AND rc.comment_key = @comment_key
        `

// app.agent_runs.mark_review_comment_handed_off.
const reviewCommentHandoffSQL = `
            UPDATE review_comments AS rc
            SET handed_off_at = COALESCE(rc.handed_off_at, now())
            FROM agent_runs AS ar
            WHERE rc.agent_run_id = ar.run_id
              AND ar.repository_full_name = @repository_full_name
              AND ar.github_issue_number = @github_issue_number
              AND rc.comment_key = @comment_key
            RETURNING rc.agent_run_id, rc.github_comment_id, rc.body_hash, rc.comment_key, rc.pr_number, rc.source, rc.watcher_verdict, rc.initial_watcher_verdict, rc.pm_decision, rc.superseded_pm_decision, rc.resolution_status, rc.original_body, rc.original_path, rc.original_line, rc.original_commit_sha, rc.original_created_at, rc.handed_off_at, rc.resolved_at, rc.addressed_by_commit_sha, rc.verification_summary, rc.verification_refs, rc.user_question, rc.user_question_reply_id, rc.runner_reply_ids, rc.rejection_reply_id, rc.rejection_reply_body_hash, rc.rejection_reply_author_login, rc.first_seen_at, rc.last_seen_at
        `

// app.agent_runs.record_review_comment_resolution.
const reviewCommentRecordSQL = `
            UPDATE review_comments AS rc
            SET pm_decision = @pm_decision,
                resolution_status = @resolution_status,
                addressed_by_commit_sha = @addressed_by_commit_sha,
                verification_summary = @verification_summary,
                verification_refs = COALESCE(
                    @verification_refs::jsonb, rc.verification_refs
                ),
                user_question = @user_question,
                user_question_reply_id = CASE WHEN @resolution_status = 'needs_user_judgment'
                    THEN @rejection_reply_id ELSE rc.user_question_reply_id END,
                runner_reply_ids = rc.runner_reply_ids || CASE
                    WHEN rc.rejection_reply_id IS NOT NULL
                         AND COALESCE(btrim(rc.rejection_reply_author_login), '') <> ''
                         AND NOT rc.runner_reply_ids @> jsonb_build_array(rc.rejection_reply_id)
                    THEN jsonb_build_array(rc.rejection_reply_id) ELSE '[]'::jsonb END || CASE WHEN @rejection_reply_id::bigint IS NULL OR @rejection_reply_author_login::text IS NULL
                    THEN '[]'::jsonb
                    ELSE jsonb_build_array(@rejection_reply_id::bigint) END,
                rejection_reply_id = @rejection_reply_id,
                rejection_reply_body_hash = @rejection_reply_body_hash,
                rejection_reply_author_login = @rejection_reply_author_login,
                resolved_at = CASE
                    WHEN @resolution_status = 'unresolved' THEN NULL
                    ELSE now()
                END
            FROM agent_runs AS ar
            WHERE rc.agent_run_id = ar.run_id
              AND ar.repository_full_name = @repository_full_name
              AND ar.github_issue_number = @github_issue_number
              AND rc.comment_key = @comment_key
              AND rc.body_hash = @expected_body_hash
              AND rc.watcher_verdict = @expected_watcher_verdict
            RETURNING rc.agent_run_id, rc.github_comment_id, rc.body_hash, rc.comment_key, rc.pr_number, rc.source, rc.watcher_verdict, rc.initial_watcher_verdict, rc.pm_decision, rc.superseded_pm_decision, rc.resolution_status, rc.original_body, rc.original_path, rc.original_line, rc.original_commit_sha, rc.original_created_at, rc.handed_off_at, rc.resolved_at, rc.addressed_by_commit_sha, rc.verification_summary, rc.verification_refs, rc.user_question, rc.user_question_reply_id, rc.runner_reply_ids, rc.rejection_reply_id, rc.rejection_reply_body_hash, rc.rejection_reply_author_login, rc.first_seen_at, rc.last_seen_at
        `

// app.agent_runs.list_review_comments.
const reviewCommentListSQL = `
            SELECT rc.agent_run_id, rc.github_comment_id, rc.body_hash, rc.comment_key, rc.pr_number, rc.source, rc.watcher_verdict, rc.initial_watcher_verdict, rc.pm_decision, rc.superseded_pm_decision, rc.resolution_status, rc.original_body, rc.original_path, rc.original_line, rc.original_commit_sha, rc.original_created_at, rc.handed_off_at, rc.resolved_at, rc.addressed_by_commit_sha, rc.verification_summary, rc.verification_refs, rc.user_question, rc.user_question_reply_id, rc.runner_reply_ids, rc.rejection_reply_id, rc.rejection_reply_body_hash, rc.rejection_reply_author_login, rc.first_seen_at, rc.last_seen_at
            FROM review_comments AS rc
            JOIN agent_runs AS ar ON ar.run_id = rc.agent_run_id
            WHERE ar.repository_full_name = @repository_full_name
              AND ar.github_issue_number = @github_issue_number
            ORDER BY rc.first_seen_at ASC
        `
