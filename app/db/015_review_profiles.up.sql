-- Reuse immutable candidate input and the existing write-once selection.
-- No new status, execution table, or backfill of historical selections.
ALTER TABLE review_workflow_selections ADD CONSTRAINT review_profile_choice CHECK (
    selected_at IS NULL OR (
        workflow_identifier = 'noninteractive' AND workflow_version = 'v1' AND (
            (NOT (review_input ? 'profile_options') AND workflow_configuration = '{}'::jsonb)
            OR ((review_input ? 'profile_options')
                AND workflow_configuration->>'profile' IN ('standard/v1', 'lightweight/v1')
                AND COALESCE(
                    review_input->'profile_options'->(workflow_configuration->>'profile')
                    = workflow_configuration, false))
        )
    )
);
