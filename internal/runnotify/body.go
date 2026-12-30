package runnotify

import (
	"fmt"
	"strings"

	"github.com/uuta/sushisoup/internal/pyshlex"
)

const recoveryInstruction = "Recovery: investigate the cause and confirm the state of any uncertain external effects before retrying. Once safe, run the command below; it selects the blocked run by ID and records who resumed it, when and why. Add --reset-fix-rounds only to reset the PR review repair allowance (pr_review_fix_rounds) to zero. Changing GitHub labels cannot retry an existing run. A row with pr_number resumes at pr_open through the existing PR watcher; a row without a PR resumes pre-PR planning and engineering."

func BlockedCommentBody(reason, runID string) string {
	longest, current := 0, 0
	for _, r := range reason {
		if r == '~' {
			current++
			longest = max(longest, current)
		} else {
			current = 0
		}
	}
	fence := strings.Repeat("~", max(3, longest+1))
	return fmt.Sprintf("Agent run blocked:\n- reason (quoted data):\n\n%s\n%s\n%s\n\n%s\n\n```sh\nsushisoup resume --run %s --reason 'Block investigated; safe to retry'\n```\n", fence, reason, fence, recoveryInstruction, pyshlex.Quote(runID))
}
