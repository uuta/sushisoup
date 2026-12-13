-- Refuse incompatible PM/review overrides without rewriting owner settings.
ALTER TABLE model_role_settings ADD CONSTRAINT model_role_settings_opencode_engineer_check
    CHECK (role = 'engineer' OR engine <> 'opencode');
