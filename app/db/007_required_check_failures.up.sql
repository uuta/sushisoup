-- Durable, head-bound required-check failure classification and remediation.

BEGIN;

ALTER TABLE public.agent_runs
    ADD COLUMN ci_fix_attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN ci_retry_attempts integer NOT NULL DEFAULT 0,
    ADD CONSTRAINT agent_runs_ci_fix_attempts_check CHECK (ci_fix_attempts >= 0),
    ADD CONSTRAINT agent_runs_ci_retry_attempts_check CHECK (ci_retry_attempts >= 0);

CREATE TABLE public.required_check_failures (
    agent_run_id uuid NOT NULL
        REFERENCES public.agent_runs(run_id) ON DELETE CASCADE,
    failure_key text NOT NULL,
    pr_number integer NOT NULL,
    head_sha text NOT NULL,
    check_name text NOT NULL,
    check_url text NOT NULL,
    check_state text NOT NULL,
    check_bucket text NOT NULL,
    workflow_name text NULL,
    evidence jsonb NOT NULL DEFAULT '[]'::jsonb,
    classification text NULL,
    decision_summary text NULL,
    decision_refs jsonb NOT NULL DEFAULT '[]'::jsonb,
    user_action text NULL,
    resolution_status text NOT NULL DEFAULT 'unresolved',
    handoff_attempts integer NOT NULL DEFAULT 0,
    handed_off_at timestamptz NULL,
    attempt_count integer NOT NULL DEFAULT 0,
    resolved_at timestamptz NULL,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT required_check_failures_pkey PRIMARY KEY (agent_run_id, failure_key),
    CONSTRAINT required_check_failures_failure_key_check CHECK (failure_key ~ '^[0-9a-f]{16}$'),
    CONSTRAINT required_check_failures_pr_number_check CHECK (pr_number > 0),
    CONSTRAINT required_check_failures_head_sha_check CHECK (head_sha ~ '^[0-9A-Fa-f]{7,64}$'),
    CONSTRAINT required_check_failures_name_check CHECK (btrim(check_name) <> ''),
    CONSTRAINT required_check_failures_url_check CHECK (btrim(check_url) <> ''),
    CONSTRAINT required_check_failures_bucket_check CHECK (check_bucket IN ('fail', 'cancel')),
    CONSTRAINT required_check_failures_evidence_check CHECK (jsonb_typeof(evidence) = 'array'),
    CONSTRAINT required_check_failures_decision_refs_check CHECK (jsonb_typeof(decision_refs) = 'array'),
    CONSTRAINT required_check_failures_classification_check CHECK (
        classification IS NULL OR classification IN (
            'valid_must_fix', 'retryable_external',
            'needs_user_judgment', 'obsolete'
        )
    ),
    CONSTRAINT required_check_failures_resolution_check CHECK (
        resolution_status IN (
            'unresolved', 'classified', 'remediation_started',
            'retry_requested', 'blocked', 'obsolete'
        )
    ),
    CONSTRAINT required_check_failures_attempts_check CHECK (
        handoff_attempts >= 0 AND attempt_count >= 0
    ),
    CONSTRAINT required_check_failures_classified_evidence_check CHECK (
        classification IS NULL OR (
            decision_summary IS NOT NULL AND btrim(decision_summary) <> ''
            AND jsonb_array_length(decision_refs) > 0
        )
    ),
    CONSTRAINT required_check_failures_user_action_check CHECK (
        classification <> 'needs_user_judgment' OR (
            user_action IS NOT NULL AND btrim(user_action) <> ''
        )
    ),
    CONSTRAINT required_check_failures_obsolete_check CHECK (
        resolution_status <> 'obsolete' OR classification IS NOT NULL
    )
);

CREATE INDEX required_check_failures_current_idx
    ON public.required_check_failures (agent_run_id, pr_number, head_sha, resolution_status);

CREATE TRIGGER required_check_failures_set_updated_at
BEFORE UPDATE ON public.required_check_failures
FOR EACH ROW EXECUTE FUNCTION set_agent_runs_updated_at();

COMMIT;
