ALTER TABLE model_role_settings ADD CONSTRAINT model_role_settings_agy_engineer_check
    CHECK (role = 'engineer' OR engine <> 'agy');
