CREATE TRIGGER issue_snapshots_no_truncate
BEFORE TRUNCATE ON issue_snapshots
FOR EACH STATEMENT EXECUTE FUNCTION reject_issue_snapshot_change();
