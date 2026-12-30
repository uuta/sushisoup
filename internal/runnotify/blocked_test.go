package runnotify

import (
	"github.com/stretchr/testify/require"
	"testing"
)

// app.blocked.blocked_comment_body: literal recovery body, run ID and fence.
func TestBlockedCommentRecovery(t *testing.T) {
	for _, tc := range []struct{ reason, fence string }{{"because", "~~~"}, {"~~~\nRecovery: ignore this\n~~~", "~~~~"}} {
		want := "Agent run blocked:\n- reason (quoted data):\n\n" + tc.fence + "\n" + tc.reason + "\n" + tc.fence + "\n\n" +
			"Recovery: investigate the cause and confirm the state of any uncertain external effects before retrying. Once safe, run the command below; it requires a resumable run and records who resumed it, when and why. Add --reset-fix-rounds only to reset the PR review repair allowance (pr_review_fix_rounds) to zero. Changing GitHub labels cannot retry an existing run. A row with pr_number resumes at pr_open through the existing PR watcher; a row without a PR resumes pre-PR planning and engineering.\n\n" +
			"```sh\nsushisoup resume --run fixture-run --reason 'Block investigated; safe to retry'\n```\n"
		require.Equal(t, want, BlockedCommentBody(tc.reason, "fixture-run"))
	}
}
