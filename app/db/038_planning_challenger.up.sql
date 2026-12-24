BEGIN;
ALTER TABLE model_role_settings
    DROP CONSTRAINT model_role_settings_role_check,
    ADD CONSTRAINT model_role_settings_role_check CHECK (role IN (
        'engineer',
        'pm',
        'pm.challenger',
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
    ));
COMMIT;
