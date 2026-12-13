package runnotify

import (
	"github.com/uuta/sushisoup/internal/pyjson"
	"testing"
)

func notificationRun(metadata *pyjson.Object) *pyjson.Object {
	return pyjson.O("repository_full_name", "fixture/repo", "github_issue_number", 1, "pr_number", 1, "branch_name", "feat/1", "runner_id", "fixture-runner", "machine_id", "fixture-machine", "block_reason", "fixture blocker", "metadata", metadata)
}

func TestAbsentBlockedCommentReason(t *testing.T) {
	run := notificationRun(pyjson.O())
	run.Set("block_reason", nil)
	if err := (Notifier{}).Comment(run); err == nil {
		t.Fatal("non-string reason accepted")
	}
}
