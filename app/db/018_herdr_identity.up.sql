-- Additive: current main remains compatible; legacy terminal coordinates are history.
ALTER TABLE agent_runs
    ADD COLUMN herdr_session text,
    ADD COLUMN herdr_workspace_id text,
    ADD COLUMN herdr_pane_id text,
    ADD COLUMN herdr_agent_name text,
    ADD COLUMN herdr_terminal_id text;
