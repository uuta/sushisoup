-- 019's unnamed table CHECK is assigned this name by PostgreSQL.
-- Keep catalog membership and its codex/claude restriction intact.
ALTER TABLE model_role_settings DROP CONSTRAINT model_role_settings_check;
