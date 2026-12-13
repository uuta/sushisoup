ALTER TABLE review_executions
    ADD COLUMN outcome text,
    ADD COLUMN next_action text,
    ADD COLUMN attempt_count integer NOT NULL DEFAULT 0,
    ADD COLUMN retry_not_before timestamptz;

UPDATE review_executions SET
    outcome = CASE state
        WHEN 'publishing' THEN 'completed'
        WHEN 'completed' THEN 'completed'
        WHEN 'obsolete' THEN 'stale'
        WHEN 'uncertain' THEN 'uncertain_writer'
        WHEN 'failed' THEN CASE
            WHEN error_code IN (
                'saved_result_missing', 'saved_result_invalid',
                'deadline_exceeded', 'cancelled', 'output_limit_exceeded',
                'event_limit_exceeded', 'descendants_remaining'
            ) THEN 'verification_required'
            ELSE 'human_attention'
        END
        ELSE NULL
    END,
    next_action = CASE state
        WHEN 'publishing' THEN 'consume'
        WHEN 'completed' THEN 'consume'
        WHEN 'obsolete' THEN 'obsolete'
        WHEN 'uncertain' THEN 'inspect_writer'
        WHEN 'failed' THEN CASE
            WHEN error_code IN (
                'saved_result_missing', 'saved_result_invalid',
                'deadline_exceeded', 'cancelled', 'output_limit_exceeded',
                'event_limit_exceeded', 'descendants_remaining'
            ) THEN 'verify'
            ELSE 'human'
        END
        ELSE NULL
    END;

ALTER TABLE review_executions
    ADD CONSTRAINT review_executions_outcome_check CHECK (outcome IS NULL OR outcome IN
        ('retryable', 'stale', 'verification_required', 'human_attention',
         'uncertain_writer', 'completed')),
    ADD CONSTRAINT review_executions_next_action_check CHECK (next_action IS NULL OR next_action IN
        ('retry', 'obsolete', 'verify', 'human', 'inspect_writer', 'consume')),
    ADD CONSTRAINT review_executions_attempt_count_check CHECK (attempt_count >= 0),
    ADD CONSTRAINT review_executions_outcome_pair_check CHECK (
        (outcome IS NULL AND next_action IS NULL) OR
        (outcome IS NOT NULL AND next_action IS NOT NULL AND (outcome, next_action) IN (
            ('retryable', 'retry'), ('stale', 'obsolete'),
            ('verification_required', 'verify'), ('human_attention', 'human'),
            ('uncertain_writer', 'inspect_writer'), ('completed', 'consume')
        ))),
    ADD CONSTRAINT review_executions_retry_time_check CHECK
        ((outcome IS NOT NULL AND outcome = 'retryable' AND retry_not_before IS NOT NULL) OR
         (outcome IS DISTINCT FROM 'retryable' AND retry_not_before IS NULL)),
    ADD CONSTRAINT review_executions_outcome_state_check CHECK (
        (state = 'queued' AND (outcome IS NULL OR outcome = 'retryable')) OR
        (state = 'running' AND outcome IS NULL) OR
        (state IN ('publishing', 'completed') AND outcome IS NOT NULL AND outcome IN
            ('verification_required', 'human_attention', 'completed')) OR
        (state = 'failed' AND outcome IS NOT NULL AND
            outcome IN ('verification_required', 'human_attention')) OR
        (state = 'uncertain' AND outcome IS NOT NULL AND outcome = 'uncertain_writer') OR
        (state = 'obsolete' AND outcome IS NOT NULL AND outcome = 'stale'));
