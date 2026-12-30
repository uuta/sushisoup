package prwatcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"os"
	"strconv"
	"time"

	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

const deliveryKey = "pr_watcher_delivery"

// Store owns the watcher pass, reconciliation, and notification queries.
type Store interface {
	ReviewExternalRequirements(string) ([]string, error)
	RecordRunNotification(string, int, string, store.WatcherEvent) (bool, error)
	RunEventRecorded(string, int, string, store.WatcherEvent) (bool, error)
	ListReviewComments(string, int) ([]*store.ReviewComment, error)
	MarkReviewCommentHandedOff(string, int, string) (*store.ReviewComment, error)
	UpsertReviewComment(string, int, store.ReviewCommentFields) (*store.ReviewComment, error)
	MarkRequiredCheckFailuresObsolete(string, int, int, string) ([]*store.CIFailure, error)
	PruneCIRetryValidationUnavailable(string, int, store.CIRetryPrune) (store.CIRetryMutation, error)
	UpsertRequiredCheckFailure(string, int, store.RequiredCheckFailure) (*store.CIFailure, error)
	ReadCIFailures(string, int) ([]*store.CIFailure, error)
	RecordRequiredCheckHandoffAttempt(string, int, string, bool) (*store.CIFailure, error)
	BeginCIRemediation(string, int, []string, string, int) (*store.WatcherRun, error)
	ClearCIRetryValidationUnavailable(string, int, int, string, string) (*store.WatcherRun, error)
	RecordCIRetryValidationUnavailable(string, int, store.CIRetryUnavailable) (store.CIRetryMutation, error)
	WatcherRun(string, int) (*store.WatcherRun, error)
	MarkBlocked(string, int, string, *store.WatcherMetadata, []string) (*store.WatcherRun, error)
	MarkDone(string, int, *store.WatcherMetadata, []string) (*store.WatcherRun, error)
	MarkPRWatcherFixing(string, int, *big.Int, store.PRFields) (*store.WatcherRun, error)
	UpdatePRFields(string, int, store.PRFields) (*store.WatcherRun, error)
	QueuedFirstClaimTime(string) (*time.Time, error)
	ForeignCommitCheck(string, int, int, string, string) (*store.ForeignCommitObservation, string, error)
	AcknowledgePRReviewContractComment(*store.WatcherRun) (*store.WatcherRun, error)
	ResetPRReviewContract(*store.WatcherRun, string, string) (*store.WatcherRun, error)
	ListPRWatchRuns() ([]*store.WatcherRun, error)
	ListMergeReconciliationRuns() ([]*store.WatcherRun, error)
	RecordIssueLabelProjectionObservation(string, int, string, int, string, string, store.IssueLabelProjection) (*store.WatcherRun, bool, error)
	CompleteObservedMerge(*store.WatcherRun, int, *store.MergeObservation) (*store.WatcherRun, error)
	CancelClosedIssue(*store.WatcherRun) (*store.WatcherRun, error)
	Close()
}

var _ Store = (*store.Store)(nil)

type Notifier interface {
	ContractReset(*store.WatcherRun, string) error
	Comment(*store.WatcherRun, string) error
	Blocked(*store.WatcherRun, bool) error
	Done(*store.WatcherRun) (bool, error)
	Ready(*store.WatcherRun, *big.Int, int) (bool, error)
}

// reconcileState is one pass over a fixed observation. run stays the pre-pass
// row; current follows fenced writes and refreshes. Later steps own metadata
// and their review/CI partitions on this same state.
type reconcileState struct {
	run, current      *store.WatcherRun
	reality           PRReality
	db                Store
	handoffs          Handoffs
	notifier          Notifier
	stderr            io.Writer
	metadata          *store.WatcherMetadata
	priorEntryCount   *big.Int
	requiredReviewers []string
	reviewState
	ciValidator                  CIRetryValidator
	ciRerunner                   CIRerunner
	ciClient                     Client
	ciFixMaximum, ciRetryMaximum int
	prReviewFixMaximum           int
	baseCheckErr                 error
}

func objectOrEmpty(v any) *pyjson.Object {
	if o, ok := v.(*pyjson.Object); ok && o != nil {
		return o
	}
	return pyjson.O()
}

func pointer[T any](value T) *T { return &value }

func valueOrZero[T any](value *T) T {
	if value != nil {
		return *value
	}
	var zero T
	return zero
}

func equalInteger(left, right *big.Int) bool {
	return left != nil && right != nil && left.Cmp(right) == 0
}

func equalPR(observed *big.Int, recorded *int) bool {
	return recorded != nil && observed != nil && observed.Cmp(big.NewInt(int64(*recorded))) == 0
}

func newReconcileState(run *store.WatcherRun, reality PRReality, db Store, h Handoffs, n Notifier, stderr io.Writer) *reconcileState {
	if stderr == nil {
		stderr = os.Stderr
	}
	count := new(big.Int)
	if watcher := run.Metadata.Watcher; watcher != nil && watcher.ReadyEntryCount != nil {
		count.Set(watcher.ReadyEntryCount)
	}
	return &reconcileState{run: run, current: run, reality: reality, db: db, handoffs: h, notifier: n, stderr: stderr, metadata: &store.WatcherMetadata{}, priorEntryCount: count, prReviewFixMaximum: 1, ciFixMaximum: 2, ciRetryMaximum: 1}
}

// reconcile remains unexported and unwired until Part 14. Append later steps
// here in Python order; each step can also be driven independently by tests.
func (s *reconcileState) reconcile() (*store.WatcherRun, error) {
	steps := []func() (*store.WatcherRun, bool, error){s.structural, s.merged, s.receipts, s.foreignCommits, s.ciBinding, s.conflict, s.ciDecisions, s.reviewRefresh, s.reviewReconcile, s.threadHold, s.rejected, s.decisions}
	for _, step := range steps {
		row, stop, e := step()
		if e != nil || stop {
			return row, e
		}
	}
	return s.current, nil
}
func (s *reconcileState) coordinates() (string, int) {
	return s.run.Repository, s.run.Issue
}
func (s *reconcileState) observedPR() *big.Int {
	n, _ := new(big.Int).SetString(s.reality.PRNumber, 10)
	return n
}
func runtimeFamily(e error) bool {
	var h *herdr.Error
	if errors.As(e, &h) {
		return true
	}
	switch reviewprotocol.Class(watcherrors.Class(e)) {
	case reviewprotocol.ClassRuntimeError, reviewprotocol.ClassAgentRunNotFound, reviewprotocol.ClassNotImplementedError, reviewprotocol.ClassRecursionError,
		herdr.ClassDeliveryNotAttempted, herdr.ClassDeliveryUncertain, herdr.ClassMalformedJSON, herdr.ClassServerAbsent,
		herdr.ClassHerdrTimeout, herdr.ClassCreationAmbiguous, herdr.ClassMissingAgent, herdr.ClassReplacedAgent,
		herdr.ClassAgentBlocked, herdr.ClassAgentUnknown, herdr.ClassLegacyIdentity, herdr.ClassHerdrRejected, herdr.ClassStartNotAttempted:
		return true
	}
	return false
}
func (s *reconcileState) refreshCurrentRun() (*store.WatcherRun, error) {
	repo, issue := s.coordinates()
	row, e := s.db.WatcherRun(repo, issue)
	if e != nil {
		if runtimeFamily(e) || reviewprotocol.IsClass(e, reviewprotocol.ClassAttributeError) {
			return s.current, nil
		}
		return nil, e
	}
	s.current = row
	return row, nil
}
func (s *reconcileState) guardedUpdate(status string, md *store.WatcherMetadata, increment bool, reason *string, clear bool) (*store.WatcherRun, bool, error) {
	repo, issue := s.coordinates()
	source := s.current.Status
	if source == "blocked" && status != "blocked" && status != "done" && status != "cancelled" {
		return s.current, false, nil
	}
	fields := store.PRFields{Metadata: md, IncrementFixRounds: increment, BlockReason: reason, ClearLease: clear}
	var row *store.WatcherRun
	var e error
	switch {
	case status == "blocked":
		why := "PR watcher blocked without a reason"
		if reason != nil && *reason != "" {
			why = *reason
		}
		row, e = s.db.MarkBlocked(repo, issue, why, md, []string{source})
	case status == "done":
		row, e = s.db.MarkDone(repo, issue, md, []string{source})
	case status == "fixing" && source != "fixing":
		row, e = s.db.MarkPRWatcherFixing(repo, issue, s.observedPR(), fields)
	default:
		pr, e2 := strconv.Atoi(s.reality.PRNumber)
		if e2 != nil {
			return nil, false, reviewprotocol.NewError(reviewprotocol.ClassOverflowError, e2.Error())
		}
		fields.PRNumber = &pr
		fields.AllowedFromStatuses = []string{source}
		if status != "fixing" {
			fields.Status = &status
		}
		row, e = s.db.UpdatePRFields(repo, issue, fields)
	}
	if e != nil {
		if !runtimeFamily(e) {
			return nil, false, e
		}
		durable, readErr := s.db.WatcherRun(repo, issue)
		if readErr != nil {
			return nil, false, readErr
		}
		receipt := durable.Metadata.Delivery
		refused := status == "fixing" && source != "fixing" && receipt != nil && (receipt.State == "pending" || receipt.State == "uncertain")
		if durable.Status == source && !refused {
			return nil, false, e
		}
		s.current = durable
		return durable, false, nil
	}
	s.current = row
	return row, true, nil
}
func (s *reconcileState) transition(status string, md *store.WatcherMetadata, increment bool) (*store.WatcherRun, error) {
	receipt := md.Delivery
	if status == "fixing" && receipt != nil && receipt.State == "delivered" && receipt.InspectionBlocker != "" {
		return s.blocked(receipt.InspectionBlocker+"; prompt delivered. Inspect the dialog; do not resend or blindly answer it.", md)
	}
	row, _, e := s.guardedUpdate(status, md, increment, nil, false)
	return row, e
}

// safeNotify contains callback panics just as Python catches Exception around
// side channels. A committed row must not be hidden by a notifier failure.
func safeNotify(f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprint(p))
		}
	}()
	return f()
}
func (s *reconcileState) warnRaised(what string, e error) {
	repo, issue := s.coordinates()
	fmt.Fprintf(s.stderr, "WARN: %s for %s#%d: %s: %s\n", what, repo, issue, watcherrors.Class(e), e)
}
func (s *reconcileState) slackBlocked(row *store.WatcherRun) {
	if e := safeNotify(func() error { return s.notifier.Blocked(row, s.run.Status != "blocked") }); e != nil {
		s.warnRaised("blocked Slack notification raised", e)
	}
}
func (s *reconcileState) notifyCommittedBlocked(row *store.WatcherRun, reason string) {
	if e := safeNotify(func() error { return s.notifier.Comment(row, reason) }); e != nil {
		s.warnRaised("blocked GitHub notification raised", e)
	}
	s.slackBlocked(row)
}
func (s *reconcileState) blocked(reason string, md *store.WatcherMetadata) (*store.WatcherRun, error) {
	row, applied, e := s.guardedUpdate("blocked", md, false, &reason, true)
	if e != nil {
		return nil, e
	}
	if applied {
		s.notifyCommittedBlocked(row, reason)
	} else if row.Status == "blocked" {
		s.slackBlocked(row)
	}
	return row, nil
}
func (s *reconcileState) callHandoff(kind string, keys []string) (evidence herdr.Delivery, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprint(p))
		}
	}()
	switch kind {
	case "review_validation":
		return s.handoffs.ReviewValidation(s.current, s.reality, keys)
	case "review_fix":
		return s.handoffs.ReviewFix(s.current, s.reality, keys)
	case "ci_classification":
		return s.handoffs.CIClassification(s.current, s.reality, keys)
	case "ci_fix":
		return s.handoffs.CIFix(s.current, s.reality, keys)
	case "conflict":
		return s.handoffs.Conflict(s.current, s.reality)
	}
	return herdr.Delivery{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, "unknown handoff kind: "+kind)
}

// dispatch returns (delivered, stop, error). On success it only mutates md,
// shared with the caller. The caller must record its attempt/handed_off_at
// BEFORE the next transition persists the delivered receipt.
func (s *reconcileState) dispatch(kind string, keys []string, md *store.WatcherMetadata, increment bool) (bool, bool, error) {
	receipt := &store.WatcherDelivery{Kind: kind, State: "pending", Keys: append([]string{}, keys...), PRNumber: s.observedPR(),
		HeadSHA: s.reality.HeadSHA, Generation: s.run.Metadata.Generation}
	judgments := map[string][]string{}
	if kind == "review_validation" || kind == "review_fix" {
		for _, key := range keys {
			for _, answer := range s.reality.ReviewJudgments[key] {
				judgments[key] = append(judgments[key], answer.CommentID)
				receipt.JudgmentReplyIDs = append(receipt.JudgmentReplyIDs, answer.CommentID)
			}
		}
	}
	md.Delivery = receipt
	_, applied, e := s.guardedUpdate("fixing", md, increment, nil, false)
	if e != nil || !applied {
		return false, true, e
	}
	// The pending receipt may still be observed by the caller of guardedUpdate.
	delivered := *receipt
	receipt = &delivered
	md.Delivery = receipt
	evidence, e := s.callHandoff(kind, keys)
	if e != nil {
		var h *herdr.Error
		if errors.As(e, &h) {
			var encodeErr error
			evidence, encodeErr = herdr.DeliveryEvidence(h.Evidence)
			if encodeErr != nil {
				return false, true, encodeErr
			}
			receipt.Evidence = evidence.Payload
		}
		if h != nil && h.NotAttempted() {
			receipt.State, receipt.TerminalError, receipt.Reason = "not_attempted", h.Code, h.Message
			if h.IsClass(herdr.ClassLegacyIdentity, herdr.ClassMissingAgent, herdr.ClassReplacedAgent) {
				identity := s.current.Binding.Audit()
				receipt.Identity = &identity
				action := "Inspect the stored identity and live dedicated session manually; do not restart, adopt or prompt a replacement."
				if h.IsClass(herdr.ClassLegacyIdentity) {
					action = "Finish or cancel the legacy Engineer run manually; do not adopt it."
				}
				display, _ := pyjson.Decode(s.current.Binding.AuditIdentity())
				reason := fmt.Sprintf("PR #%s %s delivery stopped (%s): %s. Stored Herdr identity: %s. %s", s.reality.PRNumber, kind, h.Code, h.Message, pyjson.Repr(display), action)
				receipt.BlockReason = reason
				_, e = s.blocked(reason, md)
				return false, true, e
			}
			return false, false, nil
		}
		receipt.State = "uncertain"
		reason := fmt.Sprintf("PR #%s %s delivery is uncertain (%s); do not automatically resend. Confirm whether the PM accepted the prompt and whether its writer is still active before explicitly recovering the receipt.", s.reality.PRNumber, kind, watcherrors.Class(e))
		_, e = s.blocked(reason, md)
		return false, true, e
	}
	if len(judgments) > 0 {
		md.Judgments = make(map[string][]string)
		maps.Copy(md.Judgments, s.current.Metadata.Judgments)
		maps.Copy(md.Judgments, judgments)
	}
	receipt.State, receipt.Evidence, receipt.SessionID, receipt.InspectionBlocker = "delivered", evidence.Payload, evidence.SessionID, evidence.InspectionBlocker
	if err := json.Unmarshal(evidence.Payload, &struct {
		Identity **herdr.AuditIdentity `json:"identity"`
	}{&receipt.Identity}); err != nil && len(evidence.Payload) != 0 {
		return false, true, err
	}
	return true, false, nil
}

func (s *reconcileState) structural() (*store.WatcherRun, bool, error) {
	r := s.reality
	pr := fmt.Sprint(valueOrZero(s.run.PRNumber))
	reason := ""
	verified, closed := false, false
	switch {
	case s.run.PRNumber == nil:
		reason = "PR watcher cannot verify a run without pr_number"
	case !r.Exists:
		reason = fmt.Sprintf("PR #%s does not exist on GitHub", pr)
	case !equalPR(s.observedPR(), s.run.PRNumber):
		reason = fmt.Sprintf("GitHub returned PR #%s; expected #%s", r.PRNumber, pr)
	case r.HeadBranch != s.run.Branch:
		reason = fmt.Sprintf("PR #%s head branch %s does not match %s", pr, pyjson.Repr(r.HeadBranch), pyjson.Repr(s.run.Branch))
	case r.Closed && !r.Merged:
		reason = fmt.Sprintf("PR #%s is closed without being merged", pr)
		verified, closed = true, true
	default:
		return s.current, false, nil
	}
	watcher := &store.PRWatcherObservation{Verified: verified, ReadyEntryCount: s.priorEntryCount}
	if closed {
		watcher.Closed = &closed
	}
	row, e := s.blocked(reason, &store.WatcherMetadata{Watcher: watcher})
	return row, true, e
}
func (s *reconcileState) merged() (*store.WatcherRun, bool, error) {
	if !s.reality.Merged {
		return s.current, false, nil
	}
	md := &store.WatcherMetadata{Watcher: &store.PRWatcherObservation{Verified: true, Merged: pointer(true)}}
	if s.run.HasWorkRecord {
		facts := s.reality.MergeFacts
		if facts == nil {
			s.warnRaised("merge facts unavailable", runtimeError("missing PR merge facts"))
			return s.current, true, nil
		}
		err := fillLandingFacts(facts, func(endpoint string, pages bool) (any, error) {
			args := []string{"gh", "api", "--method", "GET", endpoint}
			if pages {
				args = append(args, "--paginate", "--slurp")
			}
			v, err := s.ciClient.APIJSON(args, "merge landing commits")
			if err != nil || !pages {
				return v, err
			}
			return flattenMergePages(v)
		}, s.run.Repository, s.stderr)
		if err != nil {
			s.warnRaised("merge facts unavailable", err)
			return s.current, true, nil
		}
		md.MergeRecord = facts
	}
	row, applied, e := s.guardedUpdate("done", md, false, nil, true)
	if e != nil || !applied {
		return row, true, e
	}
	cleaned := false
	e = safeNotify(func() error { var err error; cleaned, err = s.notifier.Done(s.run); return err })
	if e != nil {
		s.warnRaised("done GitHub cleanup raised", e)
	} else if !cleaned {
		repo, issue := s.coordinates()
		fmt.Fprintf(s.stderr, "WARN: done GitHub cleanup incomplete for %s#%d; the issue may still be open or labeled\n", repo, issue)
	}
	return row, true, nil
}
func (s *reconcileState) receipts() (*store.WatcherRun, bool, error) {
	receipt := s.run.Metadata.Delivery
	if receipt == nil {
		return s.current, false, nil
	}
	reason := ""
	switch receipt.State {
	case "pending", "uncertain":
		kind := orText(receipt.Kind, "unknown")
		reason = fmt.Sprintf("PR #%s has an unconfirmed PM handoff (%s); automatic resend is forbidden. Inspect the prior delivery/writer before explicitly recovering the DB receipt; changing the label or HEAD is not confirmation.", s.reality.PRNumber, kind)
	case "delivered":
		if receipt.InspectionBlocker == "" {
			return s.current, false, nil
		}
		reason = receipt.InspectionBlocker + "; prompt already delivered. Inspect the dialog; automatic resend is forbidden. Explicitly recover the receipt after inspection."
	case "not_attempted":
		code := receipt.TerminalError
		if code != string(herdr.CodeLegacyRun) && code != string(herdr.CodeMissingAgent) && code != string(herdr.CodeReplacedAgent) {
			return s.current, false, nil
		}
		if s.current.Status == "blocked" {
			return s.current, true, nil
		}
		reason = receipt.BlockReason
		if reason == "" {
			reason = fmt.Sprintf("Engineer delivery stopped (%s): %s. Stored Herdr identity: %s. Inspect/finish the original Engineer manually; do not adopt or restart a replacement.", code, receipt.Reason, receipt.IdentityDescription())
		}
	default:
		return s.current, false, nil
	}
	row, e := s.blocked(reason, &store.WatcherMetadata{Delivery: receipt})
	return row, true, e
}

func judgmentBlockReason(details string) string {
	return "PR review comments need user judgment before automated handling: " + details + " Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run."
}

func watcherPRText(pr *int) string {
	if pr == nil {
		return "None"
	}
	return strconv.Itoa(*pr)
}

func jsonString(value any) *string {
	if text, ok := value.(string); ok {
		return &text
	}
	return nil
}
