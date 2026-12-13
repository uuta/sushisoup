package store

const (
	RunEventEngineerSessionObserved = "engineer_session_observed"     // Successful Engineer delivery observed a different CLI session.
	RunEventLegacyMetadata          = "legacy_metadata"               // Unused historical metadata archived by migration 032.
	RunEventWorktreeCleanupReserved = "worktree_cleanup_reserved"     // Durable intent before the destructive action.
	RunEventWorktreeCleanup         = "worktree_cleanup"              // One terminal worktree cleanup outcome per run.
	RunEventResumed                 = "run_resumed"                   // Owner explicitly resumed a stopped run.
	RunEventSlackBlocked            = "slack_blocked_notified"        // Workflow monitor confirmed delivery for one blocked transition.
	RunEventSlackReadyToMerge       = "slack_ready_to_merge_notified" // Slack confirmed delivery for one PR ready-to-merge entry.
	RunEventForeignCommitCheck      = "foreign_commit_check"          // PR watcher counted pre-claim commits for one PR/head/base.
	RunEventObservationFiled        = "observation_filed"             // The run's single Engineer observation, reserved before its one GitHub write.
)

var runEventKinds = map[string]string{
	RunEventEngineerSessionObserved: "pm-step-service",
	RunEventLegacyMetadata:          "032_legacy_metadata",
	RunEventWorktreeCleanupReserved: "pr-watcher",
	RunEventWorktreeCleanup:         "pr-watcher",
	RunEventResumed:                 "resume",
	RunEventSlackBlocked:            "workflow-monitor",
	RunEventSlackReadyToMerge:       "pr-watcher",
	RunEventForeignCommitCheck:      "pr-watcher",
	RunEventObservationFiled:        "pm-step-service",
}
