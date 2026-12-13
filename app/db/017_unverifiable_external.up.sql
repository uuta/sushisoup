ALTER TABLE review_results ADD COLUMN unverifiable_external jsonb
    CHECK (unverifiable_external IS NULL OR jsonb_typeof(unverifiable_external) = 'array');
