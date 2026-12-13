-- Reset/change any Claude Engineer override before rolling back. Refuse rather
-- than silently rewriting the owner's setting when it violates this CHECK.
ALTER TABLE model_role_settings ADD CONSTRAINT model_role_settings_check
    CHECK (role <> 'engineer' OR engine = 'codex');
