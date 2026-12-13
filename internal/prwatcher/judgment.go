package prwatcher

import (
	"slices"

	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/store"
)

// Replies are identified by durable runner IDs, never by shared GitHub accounts.
// Thread order anchors answers after the recorded question. Keep the context
// after PM reclassification so the subsequent fix receives the same instruction.
func (s *reconcileState) collectJudgmentReplies(rows []*store.ReviewComment) {
	s.judgmentReplyIDs = map[string]bool{}
	s.reality.ReviewJudgments = nil
	if s.reality.ReviewThreadsError != "" {
		return
	}
	runner := map[string]bool{}
	for _, row := range rows {
		ids := row.RunnerReplyIDs
		for _, id := range ids {
			runner[id.String()] = true
		}
		if id := row.RejectionReplyID; id != nil {
			runner[id.String()] = true
		}
	}
	comments := map[string]ReviewComment{}
	for _, c := range s.reality.ReviewComments {
		id, err := c.GitHubCommentID()
		if err == nil {
			comments[id.String()] = c
		}
	}
	threads := threadsByCommentID(s.reality)
	for _, row := range rows {
		question := row.UserQuestionReplyID
		if !threadReconciliable(row) {
			continue
		}
		thread, ok := threads[row.GithubCommentID.String()]
		if !ok {
			continue
		}
		// An old question without a captured ID needs explicit manual thread
		// resolution before its replies can be handed back to PM.
		legacyResolved := question == nil && thread.IsResolved && row.ResolutionStatus == "needs_user_judgment"
		accepted := s.acceptedJudgmentReplyIDs(row.CommentKey)
		if question == nil && !legacyResolved && len(accepted) == 0 {
			continue
		}
		after := legacyResolved
		for _, id := range thread.CommentIDs {
			idText := id.String()
			if idText != row.GithubCommentID.String() {
				s.judgmentReplyIDs[idText] = true
			}
			if equalInteger(id, question) {
				after = true
				continue
			}
			c, exists := comments[idText]
			if (after || (question == nil && accepted[idText])) && exists && idText != row.GithubCommentID.String() && !runner[idText] && pytext.Strip(c.Body) != "" {
				if s.reality.ReviewJudgments == nil {
					s.reality.ReviewJudgments = map[string][]ReviewComment{}
				}
				key := row.CommentKey
				s.reality.ReviewJudgments[key] = append(s.reality.ReviewJudgments[key], c)
			}
		}
	}
}

const acceptedJudgmentsKey = "pr_watcher_judgments"

// Accepted answer IDs survive PM reclassification and intervening handoffs.
// The receipt fallback supports answers delivered before the separate record.
func (s *reconcileState) acceptedJudgmentReplyIDs(key string) map[string]bool {
	metadata := s.run.Metadata
	ids, recorded := metadata.Judgments[key]
	if !recorded {
		receipt := metadata.Delivery
		if receipt == nil || receipt.State != "delivered" || !slices.Contains(receipt.Keys, key) {
			return nil
		}
		ids = receipt.JudgmentReplyIDs
	}
	accepted := map[string]bool{}
	for _, id := range ids {
		accepted[id] = true
	}
	return accepted
}

func (s *reconcileState) judgmentAlreadyDelivered(key string) bool {
	seen := s.acceptedJudgmentReplyIDs(key)
	for _, answer := range s.reality.ReviewJudgments[key] {
		if !seen[answer.CommentID] {
			return false
		}
	}
	return len(seen) > 0
}
