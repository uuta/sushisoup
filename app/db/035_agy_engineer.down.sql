-- Refuse incompatible agy catalog/usage rows rather than silently
-- rewriting the owner's settings or historical usage.
ALTER TABLE model_catalog DROP CONSTRAINT model_catalog_engine_check;
ALTER TABLE model_catalog ADD CONSTRAINT model_catalog_engine_check
    CHECK (engine IN ('codex','claude','opencode'));
ALTER TABLE model_call_usage DROP CONSTRAINT model_call_usage_engine_check;
ALTER TABLE model_call_usage ADD CONSTRAINT model_call_usage_engine_check
    CHECK (engine IN ('codex','claude','opencode'));
ALTER TABLE model_role_settings DROP CONSTRAINT model_role_settings_agy_engineer_check;
