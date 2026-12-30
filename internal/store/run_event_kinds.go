package store

const (
	RunEventPlanningCompetition     = "planning_competition"
	RunEventEngineerSessionObserved = "engineer_session_observed"     // Successful Engineer delivery observed a different CLI session.
	RunEventLegacyMetadata          = "legacy_metadata"               // Unused historical metadata archived by migration 032.
	RunEventWorktreeCleanupReserved = "worktree_cleanup_reserved"     // Durable intent before the destructive action.
	RunEventWorktreeCleanup         = "worktree_cleanup"              // One terminal worktree cleanup outcome per run.
	RunEventEnqueued                = "run_enqueued"                  // The run was queued by the run command.
	RunEventWorktreeAssigned        = "run_worktree_assigned"         // Launcher bound the path before worktree preparation.
	RunEventCancelled               = "run_cancelled"                 // Owner explicitly cancelled a blocked run.
	RunEventResumed                 = "run_resumed"                   // Owner explicitly resumed a stopped run.
	RunEventSlackBlocked            = "slack_blocked_notified"        // Workflow monitor confirmed delivery for one blocked transition.
	RunEventSlackReadyToMerge       = "slack_ready_to_merge_notified" // Slack confirmed delivery for one PR ready-to-merge entry.
	RunEventForeignCommitCheck      = "foreign_commit_check"          // PR watcher counted pre-claim commits for one PR/head/base.
	RunEventObservationFiled        = "observation_filed"             // The run's single Engineer observation, reserved before its one GitHub write.
	RunEventReviewGrowth            = "local_review_growth"
	RunEventRewriteAuthorized       = "local_review_rewrite_authorized"
	RunEventRewrite                 = "local_review_rewrite"
	RunEventPostRewriteFix          = "local_review_post_rewrite_fix"
	RunEventResidualReserved        = "local_review_residual_reserved"
	RunEventResidualFiled           = "local_review_residual_filed"
	RunEventResidualNotAttempted    = "local_review_residual_not_attempted"
	RunEventRestoreReserved         = "local_review_restore_reserved"
	RunEventResidualPRStarted       = "local_review_residual_pr_started"
	RunEventResidualPRReserved      = "local_review_residual_pr_reserved"
	RunEventResidualPRVerified      = "local_review_residual_pr_verified"
)

var runEventKinds = map[string]string{
	RunEventPlanningCompetition:     "pm-step-service",
	RunEventEngineerSessionObserved: "pm-step-service",
	RunEventLegacyMetadata:          "032_legacy_metadata",
	RunEventWorktreeCleanupReserved: "pr-watcher",
	RunEventWorktreeCleanup:         "pr-watcher",
	RunEventEnqueued:                "run",
	RunEventWorktreeAssigned:        "launcher",
	RunEventCancelled:               "cancel",
	RunEventResumed:                 "resume",
	RunEventSlackBlocked:            "workflow-monitor",
	RunEventSlackReadyToMerge:       "pr-watcher",
	RunEventForeignCommitCheck:      "pr-watcher",
	RunEventObservationFiled:        "pm-step-service",
	RunEventReviewGrowth:            "pm-step-service",
	RunEventRewriteAuthorized:       "pm-step-service",
	RunEventRewrite:                 "pm-step-service",
	RunEventPostRewriteFix:          "pm-step-service",
	RunEventResidualReserved:        "pm-step-service",
	RunEventResidualFiled:           "pm-step-service",
	RunEventResidualNotAttempted:    "pm-step-service",
	RunEventRestoreReserved:         "pm-step-service",
	RunEventResidualPRStarted:       "pm-step-service",
	RunEventResidualPRReserved:      "pm-step-service",
	RunEventResidualPRVerified:      "pm-step-service",
}
