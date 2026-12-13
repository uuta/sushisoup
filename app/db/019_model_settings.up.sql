CREATE TABLE model_catalog (
    engine text NOT NULL CHECK (engine IN ('codex','claude')),
    model text NOT NULL CHECK (length(btrim(model)) > 0 AND model !~* 'astra'),
    effort text NOT NULL CHECK (length(btrim(effort)) > 0),
    PRIMARY KEY (engine,model,effort)
);
INSERT INTO model_catalog(engine,model,effort)
SELECT engine,model,effort FROM (VALUES
    ('codex','gpt-6.1-sol'), ('claude','claude-opus-5-5')
) AS models(engine,model) CROSS JOIN (VALUES ('low'),('medium'),('high')) AS efforts(effort);
CREATE TABLE model_role_settings (
    role text PRIMARY KEY CHECK (role IN (
        'engineer',
        'pm',
        'review.standard.requirements',
        'review.standard.correctness',
        'review.standard.security',
        'review.standard.resilience',
        'review.standard.reuse',
        'review.standard.concurrency',
        'review.standard.data-migration',
        'review.standard.api-contract',
        'review.standard.ui-visual',
        'review.standard.i18n-a11y',
        'review.standard.manager',
        'review.lightweight.combined',
        'review.lightweight.manager'
    )),
    engine text NOT NULL,
    model text NOT NULL,
    effort text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (role <> 'engineer' OR engine = 'codex'),
    FOREIGN KEY (engine,model,effort) REFERENCES model_catalog(engine,model,effort) ON DELETE RESTRICT
);
ALTER TABLE pm_step_executions ADD COLUMN engine text, ADD COLUMN model text, ADD COLUMN effort text;
ALTER TABLE agent_runs ADD COLUMN engineer_engine text, ADD COLUMN engineer_model text, ADD COLUMN engineer_effort text;
