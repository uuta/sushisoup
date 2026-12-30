package monitor

import (
	"fmt"
	"strings"

	"github.com/uuta/sushisoup/internal/store"
)

// Structured provenance takes priority over free text. Reasons are a fallback
// for sources that do not record a structured outcome (including older history).
func BlockKind(reason, source string) string {
	if source == "human_attention" {
		return "オーナーの判断待ち"
	}
	r := strings.ToLower(reason)
	for _, group := range []struct {
		kind    string
		signals []string
	}{
		{"オーナーの判断待ち", []string{"owner", "user judgment", "needs_user_judgment", "product decision", "permission", "オーナー", "判断待ち", "承認待ち", "(product)", "needs a decision"}},
		{"修正回数の上限", []string{"fix-round budget", "fix round", "repair budget", "fix attempt", "修正回数", "修正上限", "engineering remediation reached its bounded limit"}},
		{"一時的な障害", []string{"timeout", "timed out", "rate limit", "connection refused", "temporarily unavailable", "transient", "一時的", "タイムアウト"}},
	} {
		for _, signal := range group.signals {
			if strings.Contains(r, signal) {
				return group.kind
			}
		}
	}
	return "その他"
}

func BuildBlockedAlert(e store.BlockedMonitorEvent) store.MonitorNotification {
	reason := strings.Join(strings.Fields(e.Reason), " ")
	if reason == "" {
		reason = "(no block_reason recorded)"
	}
	kind := BlockKind(reason, e.Source)
	runes := []rune(reason)
	if len(runes) > 300 {
		reason = string(runes[:300]) + "…"
	}
	pr := "PR: 未作成"
	if e.PR != nil {
		pr = fmt.Sprintf("PR #%d", *e.PR)
	}
	message := fmt.Sprintf("sushisoup run blocked\n%s#%d\n%s\n種類: %s\nreason: %s\nhttps://github.com/%s/issues/%d",
		e.Run.Repo, e.Run.Issue, pr, kind, reason, e.Run.Repo, e.Run.Issue)
	if !store.HasWritableTaskIssue(e.Run.SourceRepository) {
		message = fmt.Sprintf("sushisoup run blocked\nrun: %s\nsource: %s\nbase: %s\nstatus: %s\n%s\n種類: %s\nreason: %s",
			e.Run.ID, store.TaskIssueURL(e.Run.SourceRepository, e.Run.Issue), e.Run.Base, e.Run.Status, pr, kind, reason)
	}
	return store.MonitorNotification{
		Key:   fmt.Sprintf("%s:blocked:%d", e.Run.ID, e.HistoryID),
		RunID: e.Run.ID, Generation: e.Run.Generation, EpisodeID: e.HistoryID,
		Rule: "blocked_transition", Level: "blocked", Threshold: 1,
		Runner: e.Run.Runner, Machine: e.Run.Machine,
		Message: message,
	}
}
