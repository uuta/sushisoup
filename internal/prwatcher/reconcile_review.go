package prwatcher

import (
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

type CommentValidator interface {
	ValidateComment(ReviewComment) (string, error)
}
type reviewDiscrepancy struct {
	Row    *store.ReviewComment
	Reason string
}

// reviewState carries the durable partitions forward to Part 13 decisions.
type reviewState struct {
	commentValidator                                                           CommentValidator
	addressedVerifier                                                          CommitVerifier
	durable, escalated, unresolved, mustFixUnresolved                          []*store.ReviewComment
	validationUnresolved, validationFresh, validationStale, judgmentUnresolved []*store.ReviewComment
	addressedRows, rejectedRows, rejectedBlocking, gateMustFix                 []*store.ReviewComment
	divergent, unverifiable, rejectedDivergent, rejectedUnverifiable           []reviewDiscrepancy
	awaitingDurableRecordKeys                                                  map[string]bool
	inlineThreadUnknown                                                        []ReviewComment
	judgmentReplyIDs                                                           map[string]bool
}

func threadReconciliable(row *store.ReviewComment) bool {
	return row.Source == "inline_review"
}
func normalizedLegacyRejection(row *store.ReviewComment) bool {
	return row.InitialWatcherVerdict == "needs_pm_validation" && threadReconciliable(row) &&
		(valueOrZero(row.SupersededPMDecision) == "invalid" || valueOrZero(row.SupersededPMDecision) == "valid_optional") && pytext.Strip(valueOrZero(row.RejectionReplyAuthorLogin)) == ""
}
func threadsByCommentID(r PRReality) map[string]ReviewThread {
	out := map[string]ReviewThread{}
	for _, th := range r.ReviewThreads {
		for _, id := range th.CommentIDs {
			out[id.String()] = th
		}
	}
	return out
}
func matchesRecordedRejectionReply(row *store.ReviewComment, reply *ReviewComment) bool {
	return reply != nil && reply.InReplyToID != nil && equalInteger(reply.InReplyToID, row.GithubCommentID) &&
		firstRunes(reply.BodyHash(), 12) == valueOrZero(row.RejectionReplyBodyHash) && reply.Author != "" && valueOrZero(row.RejectionReplyAuthorLogin) != "" &&
		pytext.Fold(reply.Author) == pytext.Fold(valueOrZero(row.RejectionReplyAuthorLogin))
}
func (s *reconcileState) reviewRows() ([]*store.ReviewComment, error) {
	repo, issue := s.coordinates()
	rows, e := s.db.ListReviewComments(repo, issue)
	if e != nil {
		return nil, e
	}
	out := []*store.ReviewComment{}
	for _, r := range rows {
		if r.PRNumber == s.prNumber() {
			out = append(out, r)
		}
	}
	return out, nil
}
func nullableReviewText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// reviewRefresh mirrors reconcile_pr_run, Python :2865–2958.
func (s *reconcileState) reviewRefresh() (*store.WatcherRun, bool, error) {
	before, e := s.reviewRows()
	if e != nil {
		return nil, false, e
	}
	s.collectJudgmentReplies(before)
	threads := threadsByCommentID(s.reality)
	s.awaitingDurableRecordKeys = map[string]bool{}
	replies := map[string]*store.ReviewComment{}
	for _, r := range before {
		th, exists := threads[r.GithubCommentID.String()]
		if threadReconciliable(r) && r.InitialWatcherVerdict == "needs_pm_validation" && r.ResolutionStatus == "unresolved" && r.PMDecision == nil && r.HandedOffAt != nil && exists && th.IsResolved {
			s.awaitingDurableRecordKeys[r.CommentKey] = true
		}
		if r.ResolutionStatus == "rejected" && r.InitialWatcherVerdict == "needs_pm_validation" && r.RejectionReplyID != nil {
			replies[r.RejectionReplyID.String()] = r
		}
	}
	s.inlineThreadUnknown = nil
	repo, issue := s.coordinates()
	for _, c := range s.reality.ReviewComments {
		key, e := c.StableKey()
		if e != nil {
			return nil, false, e
		}
		if s.awaitingDurableRecordKeys[key] {
			continue
		}
		id, e := c.GitHubCommentID()
		if e != nil {
			return nil, false, e
		}
		if s.judgmentReplyIDs[id.String()] {
			continue
		}
		evidence := replies[id.String()]
		verified := evidence != nil && matchesRecordedRejectionReply(evidence, &c)
		if c.Source == "inline" && s.reality.ReviewThreadsError != "" {
			s.inlineThreadUnknown = append(s.inlineThreadUnknown, c)
			continue
		}
		th, exists := threads[id.String()]
		verdict := "invalid"
		if !verified && !(c.Source == "inline" && exists && th.IsResolved) {
			if s.commentValidator == nil {
				verdict = DefaultValidateComment(c)
			} else {
				verdict, e = s.commentValidator.ValidateComment(c)
				if e != nil {
					return nil, false, e
				}
			}
		}
		switch verdict {
		case "valid_must_fix", "valid_optional", "invalid", "needs_pm_validation", "needs_user_judgment":
		default:
			verdict = "needs_pm_validation"
		}
		_, e = s.db.UpsertReviewComment(repo, issue, store.ReviewCommentFields{GithubCommentID: id, BodyHash: firstRunes(c.BodyHash(), 12), PRNumber: s.prNumber(), Source: DBSource(c.Source), WatcherVerdict: verdict, OriginalBody: nullableReviewText(c.Body), OriginalPath: jsonString(c.Path), OriginalLine: reviewLine(c.Line), OriginalCommitSHA: nullableReviewText(c.CommitSHA), OriginalCreatedAt: nullableReviewText(c.CreatedAt)})
		if e != nil {
			return nil, false, e
		}
	}
	s.durable, e = s.reviewRows()
	return s.current, false, e
}
func valueFamily(e error) bool {
	switch reviewprotocol.Class(watcherrors.Class(e)) {
	case reviewprotocol.ClassValueError, reviewprotocol.ClassUnicodeError, reviewprotocol.ClassUnicodeDecodeError, reviewprotocol.ClassUnicodeEncodeError, reviewprotocol.ClassUnicodeTranslateError, reviewprotocol.ClassJSONDecodeError:
		return true
	}
	return false
}

// reconcileAddressedRows mirrors reconcile_addressed_rows, including exception families.
func reconcileAddressedRows(repo string, r PRReality, rows []*store.ReviewComment, v CommitVerifier) (divergent, unverifiable []reviewDiscrepancy, err error) {
	threads := threadsByCommentID(r)
	for _, row := range rows {
		if threadReconciliable(row) {
			if r.ReviewThreadsError != "" {
				unverifiable = append(unverifiable, reviewDiscrepancy{row, "GitHub review-thread state is unavailable: " + r.ReviewThreadsError})
				continue
			}
			th, ok := threads[row.GithubCommentID.String()]
			if !ok {
				divergent = append(divergent, reviewDiscrepancy{row, fmt.Sprintf("no GitHub review thread contains inline comment %s, so its 'addressed' resolution cannot be corroborated", row.GithubCommentID.String())})
				continue
			}
			if !th.IsResolved {
				divergent = append(divergent, reviewDiscrepancy{row, fmt.Sprintf("GitHub reports this review thread as still unresolved (isResolved=false, isOutdated=%t), but the PM recorded it as addressed", th.IsOutdated)})
				continue
			}
		}
		if v == nil {
			unverifiable = append(unverifiable, reviewDiscrepancy{row, "no 'addressed' commit verifier is wired, so the recorded fix commit could not be re-checked against GitHub"})
			continue
		}
		number, e := strconv.Atoi(r.PRNumber)
		if e != nil {
			return nil, nil, reviewprotocol.NewError(reviewprotocol.ClassOverflowError, e.Error())
		}
		_, e = v.VerifyAddressedCommit(repo, number, valueOrZero(row.AddressedByCommitSHA), row.Timestamp(), valueOrZero(row.OriginalPath))
		if e != nil {
			switch {
			case valueFamily(e):
				divergent = append(divergent, reviewDiscrepancy{row, e.Error()})
			case runtimeFamily(e):
				unverifiable = append(unverifiable, reviewDiscrepancy{row, "fix commit could not be re-checked on GitHub: " + e.Error()})
			default:
				return nil, nil, e
			}
		}
	}
	return
}

// reconcileRejectedRows mirrors reconcile_rejected_rows.
func reconcileRejectedRows(r PRReality, rows []*store.ReviewComment) (divergent, unverifiable []reviewDiscrepancy, err error) {
	if r.ReviewThreadsError != "" {
		for _, row := range rows {
			if threadReconciliable(row) {
				unverifiable = append(unverifiable, reviewDiscrepancy{row, "GitHub review-thread state is unavailable: " + r.ReviewThreadsError})
			}
		}
		return
	}
	comments := map[string]ReviewComment{}
	for _, c := range r.ReviewComments {
		id, e := c.GitHubCommentID()
		if e != nil {
			return nil, nil, e
		}
		comments[id.String()] = c
	}
	threads := threadsByCommentID(r)
	for _, row := range rows {
		if !threadReconciliable(row) {
			continue
		}
		reply, ok := comments[row.RejectionReplyID.String()]
		if !ok || !matchesRecordedRejectionReply(row, &reply) {
			divergent = append(divergent, reviewDiscrepancy{row, "recorded GitHub rejection reply is missing, edited, has the wrong parent, or was not authored by the verified PM actor"})
			continue
		}
		th, ok := threads[row.GithubCommentID.String()]
		hasReply := false
		for _, id := range th.CommentIDs {
			hasReply = hasReply || equalInteger(id, row.RejectionReplyID)
		}
		if !ok || !hasReply {
			divergent = append(divergent, reviewDiscrepancy{row, "rejection reply is not in the original GitHub review thread"})
			continue
		}
		if !th.IsResolved {
			divergent = append(divergent, reviewDiscrepancy{row, "GitHub reports the rejected review thread as unresolved"})
		}
	}
	return
}
func reviewKeys(rows []*store.ReviewComment) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.CommentKey)
	}
	return out
}
func discrepancyMetadata(rows []reviewDiscrepancy) []store.ReviewDiscrepancy {
	out := make([]store.ReviewDiscrepancy, 0, len(rows))
	for _, d := range rows {
		out = append(out, store.ReviewDiscrepancy{CommentKey: d.Row.CommentKey, Reason: d.Reason})
	}
	return out
}
func blockingVerdict(v string) bool {
	return v == "valid_must_fix" || v == "needs_user_judgment"
}

// reviewReconcile mirrors reconcile_pr_run :2960–3106.
func (s *reconcileState) reviewReconcile() (*store.WatcherRun, bool, error) {
	s.escalated = nil
	s.unresolved = nil
	s.mustFixUnresolved = nil
	s.validationUnresolved = nil
	s.validationFresh = nil
	s.validationStale = nil
	s.judgmentUnresolved = nil
	s.addressedRows = nil
	s.rejectedRows = nil
	s.rejectedBlocking = nil
	for _, r := range s.durable {
		if s.judgmentReplyIDs[r.GithubCommentID.String()] {
			continue
		}
		if r.ResolutionStatus == "needs_user_judgment" && len(s.reality.ReviewJudgments[r.CommentKey]) > 0 {
			s.validationUnresolved = append(s.validationUnresolved, r)
			if s.judgmentAlreadyDelivered(r.CommentKey) {
				s.validationStale = append(s.validationStale, r)
			} else {
				s.validationFresh = append(s.validationFresh, r)
			}
			continue
		}
		switch r.ResolutionStatus {
		case "needs_user_judgment":
			s.escalated = append(s.escalated, r)
		case "unresolved":
			s.unresolved = append(s.unresolved, r)
			if r.WatcherVerdict == "valid_must_fix" || (r.InitialWatcherVerdict == "needs_pm_validation" && valueOrZero(r.PMDecision) == "valid_must_fix") {
				s.mustFixUnresolved = append(s.mustFixUnresolved, r)
			}
			if (r.WatcherVerdict == "needs_pm_validation" && r.PMDecision == nil) || normalizedLegacyRejection(r) {
				s.validationUnresolved = append(s.validationUnresolved, r)
				if r.HandedOffAt == nil {
					s.validationFresh = append(s.validationFresh, r)
				} else if !s.awaitingDurableRecordKeys[r.CommentKey] {
					s.validationStale = append(s.validationStale, r)
				}
			}
			if r.WatcherVerdict == "needs_user_judgment" {
				s.judgmentUnresolved = append(s.judgmentUnresolved, r)
			}
		case "addressed":
			s.addressedRows = append(s.addressedRows, r)
		case "rejected":
			s.rejectedRows = append(s.rejectedRows, r)
			if blockingVerdict(r.WatcherVerdict) {
				s.rejectedBlocking = append(s.rejectedBlocking, r)
			}
		}
	}
	repo, _ := s.coordinates()
	var e error
	s.divergent, s.unverifiable, e = reconcileAddressedRows(repo, s.reality, s.addressedRows, s.addressedVerifier)
	if e != nil {
		return nil, false, e
	}
	candidates := []*store.ReviewComment{}
	for _, r := range s.rejectedRows {
		if r.InitialWatcherVerdict == "needs_pm_validation" {
			candidates = append(candidates, r)
		}
	}
	s.rejectedDivergent, s.rejectedUnverifiable, e = reconcileRejectedRows(s.reality, candidates)
	if e != nil {
		return nil, false, e
	}
	s.gateMustFix = append([]*store.ReviewComment{}, s.mustFixUnresolved...)
	for _, d := range s.divergent {
		s.gateMustFix = append(s.gateMustFix, d.Row)
	}
	s.gateMustFix = append(s.gateMustFix, s.rejectedBlocking...)
	awaiting := []string{}
	for k := range s.awaitingDurableRecordKeys {
		awaiting = append(awaiting, k)
	}
	sort.Strings(awaiting)
	questions := []store.ReviewQuestion{}
	for _, r := range s.escalated {
		questions = append(questions, store.ReviewQuestion{CommentKey: r.CommentKey, Question: r.UserQuestion})
	}
	handed := []*store.ReviewComment{}
	for _, r := range s.durable {
		if r.HandedOffAt != nil {
			handed = append(handed, r)
		}
	}
	comments := &store.ReviewReconciliation{
		Total: len(s.durable), MustFixUnresolved: reviewKeys(s.mustFixUnresolved), JudgmentUnresolved: reviewKeys(s.judgmentUnresolved),
		ValidationUnresolved: reviewKeys(s.validationUnresolved), AwaitingDecision: awaiting, Escalated: reviewKeys(s.escalated),
		UserQuestions: questions, HandedOff: reviewKeys(handed), Addressed: reviewKeys(s.addressedRows), Rejected: reviewKeys(s.rejectedRows),
		RejectedDivergent: discrepancyMetadata(s.rejectedDivergent), RejectedUnverifiable: discrepancyMetadata(s.rejectedUnverifiable),
		RejectedBlocking: reviewKeys(s.rejectedBlocking), AddressedDivergent: discrepancyMetadata(s.divergent), AddressedUnverifiable: discrepancyMetadata(s.unverifiable),
	}
	r := s.reality
	s.metadata = &store.WatcherMetadata{Watcher: &store.PRWatcherObservation{Verified: true, PRNumber: s.observedPR(), HeadBranch: &r.HeadBranch, CIGreen: &r.CIGreen, Merged: &r.Merged, Closed: &r.Closed, ReadyEntryCount: s.priorEntryCount, ReviewComments: comments}}
	if marker := s.run.Metadata.Conflict; marker != nil && r.Mergeable == "MERGEABLE" && equalInteger(marker.PRNumber, s.observedPR()) {
		s.metadata.Conflict = &store.PRConflict{}
	}
	return s.current, false, nil
}

// threadHold mirrors reconcile_pr_run :3124–3180. The escalation uses Slack only.
func (s *reconcileState) threadHold() (*store.WatcherRun, bool, error) {
	stale := []*store.ReviewComment{}
	for _, r := range s.durable {
		if s.reality.ReviewThreadsError != "" && threadReconciliable(r) && (blockingVerdict(r.WatcherVerdict) || r.WatcherVerdict == "needs_pm_validation" || normalizedLegacyRejection(r)) && (r.ResolutionStatus == "unresolved" || r.ResolutionStatus == "rejected") {
			stale = append(stale, r)
		}
	}
	if len(s.inlineThreadUnknown) == 0 && len(stale) == 0 {
		return s.current, false, nil
	}
	judgment := append(append([]*store.ReviewComment{}, s.escalated...), s.judgmentUnresolved...)
	if len(judgment) > 0 {
		parts := []string{}
		for _, r := range judgment[:min(20, len(judgment))] {
			q := orText(valueOrZero(r.UserQuestion), "concrete question is missing")
			parts = append(parts, r.CommentKey+": "+pytext.Strip(q))
		}
		reason := judgmentBlockReason(strings.Join(parts, "; "))
		row, applied, e := s.guardedUpdate("blocked", s.metadata, false, &reason, true)
		if e == nil && applied {
			s.slackBlocked(row)
		}
		return row, true, e
	}
	keys := []string{}
	for _, c := range s.inlineThreadUnknown {
		key, e := c.StableKey()
		if e != nil {
			return nil, false, e
		}
		keys = append(keys, key)
	}
	for _, r := range stale {
		key := r.CommentKey
		found := false
		for _, k := range keys {
			found = found || k == key
		}
		if !found {
			keys = append(keys, key)
		}
	}
	keys = keys[:min(20, len(keys))]
	s.metadata.Watcher.ReviewComments.ThreadStateUnavailable = &store.ReviewThreadUnavailable{CommentKeys: keys, Reason: s.reality.ReviewThreadsError}
	repo, issue := s.coordinates()
	fmt.Fprintf(s.stderr, "WARN: %s#%d (PR #%s) not advancing: review-thread state is unavailable for inline comment(s) %s: %s\n", repo, issue, s.reality.PRNumber, strings.Join(keys, ", "), s.reality.ReviewThreadsError)
	row, e := s.transition("pr_watching", s.metadata, false)
	return row, true, e
}
func (s *reconcileState) rejected() (*store.WatcherRun, bool, error) {
	if len(s.rejectedDivergent) > 0 {
		parts := []string{}
		for _, d := range s.rejectedDivergent[:min(20, len(s.rejectedDivergent))] {
			parts = append(parts, d.Row.CommentKey+" ("+d.Reason+")")
		}
		row, e := s.blocked("PM-rejected inline review comments lack the required matching GitHub reply/resolved-thread state: "+strings.Join(parts, "; "), s.metadata)
		return row, true, e
	}
	if len(s.rejectedUnverifiable) > 0 {
		row, e := s.transition("pr_watching", s.metadata, false)
		return row, true, e
	}
	return s.current, false, nil
}

func reviewLine(value any) *int {
	switch line := value.(type) {
	case int:
		return &line
	case *big.Int:
		if line != nil && line.IsInt64() {
			return pointer(int(line.Int64()))
		}
	}
	return nil
}
