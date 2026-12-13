BEGIN;
DROP TABLE run_transition_monitor;
DROP FUNCTION observe_run_transition(text, text, jsonb);
COMMIT;
