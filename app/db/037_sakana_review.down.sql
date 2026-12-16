ALTER TABLE model_catalog DROP CONSTRAINT model_catalog_engine_check;
ALTER TABLE model_catalog ADD CONSTRAINT model_catalog_engine_check
    CHECK (engine IN ('codex','claude','opencode','agy'));
ALTER TABLE model_call_usage DROP CONSTRAINT model_call_usage_engine_check;
ALTER TABLE model_call_usage ADD CONSTRAINT model_call_usage_engine_check
    CHECK (engine IN ('codex','claude','opencode','agy'));
ALTER TABLE model_role_settings DROP CONSTRAINT model_role_settings_sakana_engineer_check;
ALTER TABLE model_catalog DROP CONSTRAINT model_catalog_sakana_effort_check;
