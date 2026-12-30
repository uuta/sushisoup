package prwatcher

import (
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func decisionKeys(rows []*store.ReviewComment) []string {
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = row.CommentKey
	}
	return keys
}
func discrepancyDetails(rows []reviewDiscrepancy, separator string) string {
	parts := []string{}
	for _, d := range rows[:min(20, len(rows))] {
		parts = append(parts, d.Row.CommentKey+separator+d.Reason)
	}
	return strings.Join(parts, "; ")
}

// decisions ports reconcile_pr_run :3196-3386. Earlier steps have prepared all
// partitions. Production always supplies Handoffs; the Python nil-dispatcher
// seams (:3241-3244, :3324-3329) are intentionally unreachable here.
func (s *reconcileState) decisions() (*store.WatcherRun, bool, error) {
	reviewed := map[string]bool{}
	for _, login := range s.reality.ReviewedLogins {
		reviewed[NormalizeLogin(login)] = true
	}
	complete := true
	for _, login := range s.requiredReviewers {
		complete = complete && reviewed[NormalizeLogin(login)]
	}
	rounds := s.run.PRReviewFixRounds
	if rounds < 0 {
		return nil, true, reviewprotocol.NewError(reviewprotocol.ClassValueError, "pr_review_fix_rounds must be >= 0")
	}
	phase := "pr_watching"
	if len(s.gateMustFix) > 0 {
		if rounds < s.prReviewFixMaximum {
			phase = "fixing"
		} else {
			phase = "blocked"
		}
	} else if s.reality.CIGreen && complete && s.reality.Mergeable != "CONFLICTING" {
		phase = "ready_to_merge"
	}
	finish := func(status string) (*store.WatcherRun, bool, error) {
		row, err := s.transition(status, s.metadata, false)
		return row, true, err
	}
	block := func(reason string) (*store.WatcherRun, bool, error) {
		row, err := s.blocked(reason, s.metadata)
		return row, true, err
	}
	if len(s.gateMustFix) > 0 && phase == "fixing" {
		delivered, stop, err := s.dispatch("review_fix", decisionKeys(s.gateMustFix), s.metadata, true)
		if err != nil || stop {
			return s.current, true, err
		}
		if !delivered {
			return block("PR review fix round was recorded but its PM prompt was not sent; restore the pane and explicitly recover this attempt without granting another automatic fix round.")
		}
		return finish("fixing")
	}
	if len(s.gateMustFix) > 0 && phase == "blocked" {
		parts := []string{}
		if len(s.mustFixUnresolved) > 0 {
			parts = append(parts, "valid must-fix PR review comments remain after the automated fix attempt: "+strings.Join(decisionKeys(s.mustFixUnresolved[:min(20, len(s.mustFixUnresolved))]), ", "))
		}
		if len(s.divergent) > 0 {
			details := []string{}
			for _, d := range s.divergent[:min(20, len(s.divergent))] {
				details = append(details, d.Row.CommentKey+" ("+d.Reason+")")
			}
			parts = append(parts, "PR review comments recorded as addressed are contradicted by GitHub: "+strings.Join(details, "; "))
		}
		if len(s.rejectedBlocking) > 0 {
			details := []string{}
			for _, row := range s.rejectedBlocking[:min(20, len(s.rejectedBlocking))] {
				details = append(details, row.CommentKey+" ("+row.WatcherVerdict+")")
			}
			parts = append(parts, "PR review comments the watcher judged blocking were rejected by the PM without a fix; they must be addressed or escalated to a human: "+strings.Join(details, ", "))
		}
		reason := strings.Join(parts, " | ")
		s.metadata.FixLimitReason = &reason
		return block(reason)
	}
	judgment := append(append([]*store.ReviewComment{}, s.escalated...), s.judgmentUnresolved...)
	if len(judgment) > 0 {
		details := []string{}
		for _, row := range judgment[:min(20, len(judgment))] {
			question := pytext.Strip(valueOrZero(row.UserQuestion))
			if question == "" {
				question = "concrete question is missing"
			}
			details = append(details, row.CommentKey+": "+question)
		}
		return block(judgmentBlockReason(strings.Join(details, "; ")))
	}
	if len(s.validationStale) > 0 {
		return block("PR review comments were handed to the PM for validation, but the watcher was re-armed without a durable PM decision: " + strings.Join(decisionKeys(s.validationStale[:min(20, len(s.validationStale))]), ", "))
	}
	if len(s.validationFresh) > 0 {
		keys := decisionKeys(s.validationFresh)
		delivered, stop, err := s.dispatch("review_validation", keys, s.metadata, false)
		if err != nil || stop {
			return s.current, true, err
		}
		if !delivered {
			return finish("pr_watching")
		}
		repo, issue := s.coordinates()
		for _, key := range keys {
			if _, err := s.db.MarkReviewCommentHandedOff(repo, issue, key); err != nil {
				return nil, true, err
			}
		}
		comments := s.metadata.Watcher.ReviewComments
		handed := map[string]bool{}
		for _, key := range comments.HandedOff {
			handed[key] = true
		}

		for _, key := range keys {
			handed[key] = true
		}
		sorted := []string{}
		for key := range handed {
			sorted = append(sorted, key)
		}
		sort.Strings(sorted)
		comments.HandedOff = sorted
		return finish("fixing")
	}
	if len(s.unverifiable) > 0 {
		repo, issue := s.coordinates()
		fmt.Fprintf(s.stderr, "WARN: %s#%d (PR #%s) not advancing: %s\n", repo, issue, s.reality.PRNumber, discrepancyDetails(s.unverifiable, ": "))
		return finish("pr_watching")
	}
	if len(s.awaitingDurableRecordKeys) > 0 {
		return finish("pr_watching")
	}
	if phase == "ready_to_merge" && s.baseCheckErr != nil {
		s.warnRaised(fmt.Sprintf("foreign commit check for PR #%s unavailable; holding ready_to_merge", s.reality.PRNumber), s.baseCheckErr)
		phase = "pr_watching"
	}
	count := new(big.Int).Set(s.priorEntryCount)
	if s.run.Status != "ready_to_merge" && phase == "ready_to_merge" {
		count.Add(count, big.NewInt(1))
	}
	s.metadata.Watcher.ReadyEntryCount = count
	updated, err := s.transition(phase, s.metadata, false)
	if err != nil {
		return updated, true, err
	}
	if updated.Status == "ready_to_merge" {
		optional := 0
		for _, row := range s.unresolved {
			if row.WatcherVerdict == "valid_optional" || row.WatcherVerdict == "invalid" {
				optional++
			}
		}
		if err := safeNotify(func() error { _, err := s.notifier.Ready(updated, count, optional); return err }); err != nil {
			repo, issue := s.coordinates()
			fmt.Fprintf(s.stderr, "WARN: ready_to_merge Slack notify raised for %s#%d (PR #%s): %s: %s\n", repo, issue, s.reality.PRNumber, watcherrors.Class(err), err)
		}
	}
	return updated, true, nil
}
