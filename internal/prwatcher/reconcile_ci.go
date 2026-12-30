package prwatcher

import (
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

// CIRetryValidator and CIRerunner preserve the separate pre-spend observation
// and post-spend effect. Neither callback is wired to a live job before Part 15.
type CIRetryValidator interface {
	ValidateCIRetry(*store.WatcherRun, PRReality, RequiredCheck) (*ActionsJobObservation, error)
}
type CIRerunner interface {
	RetryCI(*store.WatcherRun, RequiredCheck, ActionsJobObservation) (bool, error)
}

const externalChecksGrace = 15 * time.Minute

func (s *reconcileState) externalChecks() (*store.WatcherRun, bool, error) {
	if s.run.HasWritableTaskIssue() {
		return s.current, false, nil
	}
	if _, err := s.run.ApprovedSnapshot(); err != nil {
		row, err := s.blocked(err.Error(), s.metadata)
		return row, true, err
	}
	r := s.reality
	if r.RollupKnown && r.RollupHasChecks && len(r.RequiredChecks) > 0 {
		return s.current, false, nil
	}
	if r.RollupKnown && !r.RollupHasChecks && len(r.RequiredChecks) == 0 && !r.CreatedAt.IsZero() {
		now := s.now
		if now == nil {
			now = time.Now
		}
		if !now().Before(r.CreatedAt.Add(externalChecksGrace)) {
			row, err := s.blocked("no checks reported 15 minutes after PR creation; enable workflows on the work repository and verify they run on this PR", s.metadata)
			return row, true, err
		}
	}
	s.reality.CIGreen = false
	return s.current, false, nil
}

func (s *reconcileState) prNumber() int {
	n, _ := strconv.Atoi(s.reality.PRNumber)
	return n
}
func (s *reconcileState) failedRequired() []RequiredCheck {
	out := []RequiredCheck{}
	for _, c := range s.reality.RequiredChecks {
		if c.Bucket == "fail" || c.Bucket == "cancel" {
			out = append(out, c)
		}
	}
	return out
}

// ciBinding mirrors reconcile_pr_run's required-check failure gate (:2369-2427).
func (s *reconcileState) ciBinding() (*store.WatcherRun, bool, error) {
	r := s.reality
	if len(r.RequiredChecks) > 0 && r.HeadSHA == "" {
		row, e := s.blocked(fmt.Sprintf("PR #%s has required checks but GitHub returned no headRefOid, so failures cannot be safely bound to a revision", r.PRNumber), &store.WatcherMetadata{Watcher: &store.PRWatcherObservation{CIGreen: pointer(false), ReadyEntryCount: s.priorEntryCount}})
		return row, true, e
	}
	repo, _ := s.coordinates()
	if r.HeadSHA != "" {
		if _, e := s.db.MarkRequiredCheckFailuresObsolete(s.run.RunID, s.prNumber(), r.HeadSHA); e != nil {
			return nil, false, e
		}
		ids := []string{}
		seen := map[string]bool{}
		for _, c := range r.RequiredChecks {
			if target := s.ciClient.ActionsJobRef(c.URL, repo); target != nil && !seen[target.RunID] {
				ids = append(ids, target.RunID)
				seen[target.RunID] = true
			}
		}
		sort.Strings(ids)
		result, e := s.db.PruneCIRetryValidationUnavailable(s.run.RunID, store.CIRetryPrune{PRNumber: s.prNumber(), CurrentHeadSHA: r.HeadSHA, CurrentActionsRunIDs: ids, ExpectedStatus: s.current.Status})
		if e != nil {
			return nil, false, e
		}
		s.current = result.Run
		if !result.Applied {
			return s.current, true, nil
		}
		if result.EnteredBlocked {
			reason := valueOrZero(s.current.BlockReason)
			if reason == "" {
				reason = "Required CI retry validation live episodes exceed the durable retained-entry cap; reduce or consolidate current Actions runs, then re-enqueue the issue"
			}
			s.notifyCommittedBlocked(s.current, reason)
			return s.current, true, nil
		}
	}
	for _, c := range s.failedRequired() {
		evidence := []store.CheckFailureEvidence{}
		for _, v := range RedactFailureEvidence(c.Evidence) {
			line, err := pyjson.EncodeEvidence(v.Get("line"), pyjson.Unicode)
			if err != nil {
				return nil, false, err
			}
			if _, ok := v.Lookup("line"); !ok {
				line = nil
			}
			evidence = append(evidence, store.CheckFailureEvidence{Source: text(v.Get("source")), Message: text(v.Get("message")), Level: jsonString(v.Get("level")), Path: jsonString(v.Get("path")), Line: json.RawMessage(line)})
		}
		if len(evidence) == 0 {
			message := RedactFailureText(c.Description)
			if message == "" {
				message = "GitHub state=" + RedactFailureText(c.State)
			}
			evidence = append(evidence, store.CheckFailureEvidence{Source: "check", Message: message})
		}
		var workflow *string
		if c.Workflow != "" {
			v := c.Workflow
			workflow = &v
		}
		_, e := s.db.UpsertRequiredCheckFailure(s.run.RunID, store.RequiredCheckFailure{FailureKey: c.FailureKey(r.HeadSHA), PRNumber: s.prNumber(), HeadSHA: r.HeadSHA, CheckName: c.Name, CheckURL: c.URL, CheckState: c.State, CheckBucket: c.Bucket, WorkflowName: workflow, Evidence: evidence})
		if e != nil {
			return nil, false, e
		}
	}
	return s.current, false, nil
}

const conflictMarkerKey = "pr_conflict"
const conflictHandoffMaxDeliveryFailures = 3
const ciHandoffMaxDeliveryFailures = 2

// nonnegativeInteger excludes Python bool and floats, retaining unbounded ints.
func nonnegativeInteger(v *big.Int) *big.Int {
	n := new(big.Int)
	if v != nil && v.Sign() >= 0 {
		n.Set(v)
	}
	return n
}

func (s *reconcileState) conflict() (*store.WatcherRun, bool, error) {
	r := s.reality
	if r.Mergeable != "CONFLICTING" {
		return s.current, false, nil
	}
	md := &store.WatcherMetadata{Watcher: &store.PRWatcherObservation{Verified: true, PRNumber: s.observedPR(), HeadBranch: &r.HeadBranch, CIGreen: &r.CIGreen, Merged: pointer(false), Closed: pointer(false), Conflicting: pointer(true), HeadSHA: &r.HeadSHA, BaseBranch: &r.BaseBranch, ReadyEntryCount: s.priorEntryCount}}
	transition := func(status string) (*store.WatcherRun, bool, error) {
		row, e := s.transition(status, md, false)
		return row, true, e
	}
	block := func(reason string) (*store.WatcherRun, bool, error) {
		row, e := s.blocked(reason, md)
		return row, true, e
	}
	if r.HeadSHA == "" {
		return transition("pr_watching")
	}
	marker := s.run.Metadata.Conflict
	if marker == nil || !equalInteger(marker.PRNumber, s.observedPR()) {
		marker = &store.PRConflict{}
	}
	sha := valueOrZero(marker.HeadSHA)
	failures := nonnegativeInteger(marker.DeliveryFailures)
	sameEpisode := sha == r.HeadSHA && marker.BaseBranch != nil && *marker.BaseBranch == r.BaseBranch
	succeeded := sha != "" && failures.Sign() == 0
	if succeeded && sameEpisode {
		return transition("fixing")
	}
	if succeeded && sha != r.HeadSHA {
		base := r.BaseBranch
		if base == "" {
			base = "(unknown)"
		}
		return block(fmt.Sprintf("PR #%s still CONFLICTING after a new push: base-branch recovery was handed off for head %s, the head is now %s, and GitHub still reports CONFLICTING against base %s. The automated recovery has had its attempt; the run needs a decision on how the remaining conflict should resolve (see the PM's escalation on the issue for the conflicting files and sections)", r.PRNumber, sha, r.HeadSHA, base))
	}
	if failures.Sign() != 0 && !sameEpisode {
		failures.SetInt64(0)
	}
	delivered := false
	if s.handoffs != nil {
		var stop bool
		var e error
		delivered, stop, e = s.dispatch("conflict", []string{}, md, false)
		if stop || e != nil {
			return s.current, true, e
		}
	}
	if delivered {
		failures.SetInt64(0)
	} else {
		failures.Add(failures, big.NewInt(1))
	}
	md.Conflict = &store.PRConflict{PRNumber: s.observedPR(), HeadSHA: &r.HeadSHA, BaseBranch: &r.BaseBranch, DeliveryFailures: failures}
	if delivered {
		return transition("fixing")
	}
	if failures.Cmp(big.NewInt(conflictHandoffMaxDeliveryFailures)) >= 0 {
		return block(fmt.Sprintf("PR #%s is CONFLICTING but the rebase hand-off could not be delivered to the PM pane after %s attempts; the pane appears durably unavailable", r.PRNumber, failures))
	}
	return transition("pr_watching")
}

func failureKeys(records []*store.CIFailure) []string {
	keys := make([]string, len(records))
	for i, r := range records {
		keys[i] = r.Key
	}
	return keys
}
func ciPartition(records []*store.CIFailure, classification string) []*store.CIFailure {
	out := []*store.CIFailure{}
	for _, r := range records {
		if r.Classification == classification {
			out = append(out, r)
		}
	}
	return out
}
func ciStarted(records []*store.CIFailure) []*store.CIFailure {
	out := []*store.CIFailure{}
	for _, r := range records {
		if r.AttemptCount > 0 {
			out = append(out, r)
		}
	}
	return out
}

// ciDecisions mirrors reconcile_pr_run (:2581-2848). An empty partition falls
// through to the later review steps; CI actions always finish this pass.
func (s *reconcileState) ciDecisions() (*store.WatcherRun, bool, error) {
	failed := s.failedRequired()
	if len(failed) == 0 {
		return s.current, false, nil
	}
	repo, _ := s.coordinates()
	r := s.reality
	rows, e := s.db.ReadCIFailures(s.run.RunID)
	if e != nil {
		return nil, false, e
	}
	currentKeys := map[string]bool{}
	for _, c := range failed {
		currentKeys[c.FailureKey(r.HeadSHA)] = true
	}
	records := []*store.CIFailure{}
	checksMeta := []store.RequiredCheckObservation{}
	for _, row := range rows {
		if row.PRNumber != s.prNumber() || row.HeadSHA != r.HeadSHA || row.ResolutionStatus == "obsolete" || !currentKeys[row.Key] {
			continue
		}
		records = append(records, row)
		checksMeta = append(checksMeta, store.RequiredCheckObservation{FailureKey: row.Key, Name: row.CheckName, URL: row.CheckURL, State: row.CheckState, Classification: nullableReviewText(row.Classification), AttemptCount: row.AttemptCount})
	}
	md := &store.WatcherMetadata{Watcher: &store.PRWatcherObservation{Verified: true, PRNumber: s.observedPR(), HeadSHA: &r.HeadSHA, CIGreen: pointer(false), RequiredChecks: &checksMeta, ReadyEntryCount: s.priorEntryCount}}
	block := func(reason string) (*store.WatcherRun, bool, error) {
		row, e := s.blocked(reason, md)
		return row, true, e
	}
	transition := func(status string) (*store.WatcherRun, bool, error) {
		row, e := s.transition(status, md, false)
		return row, true, e
	}
	fresh, stale := []*store.CIFailure{}, []*store.CIFailure{}
	for _, row := range records {
		if row.Classification == "" {
			if row.HandedOffAt == nil {
				fresh = append(fresh, row)
			} else {
				stale = append(stale, row)
			}
		}
	}
	if len(stale) > 0 {
		return block("Required CI failures were handed to the PM, but the watcher was re-armed without a durable classification: " + strings.Join(failureKeys(stale), ", "))
	}
	if len(fresh) > 0 {
		keys := failureKeys(fresh)
		if s.handoffs == nil {
			return block("Terminal required CI failures need PM classification, but no live PM dispatcher is available: " + strings.Join(keys, ", "))
		}
		maxAttempts := 0
		for _, key := range keys {
			attempted, e := s.db.RecordRequiredCheckHandoffAttempt(s.run.RunID, key, false)
			if e != nil {
				return nil, false, e
			}
			maxAttempts = max(maxAttempts, attempted.HandoffAttempts)
		}
		delivered, stop, e := s.dispatch("ci_classification", keys, md, false)
		if e != nil || stop {
			return s.current, true, e
		}
		if delivered {
			for _, key := range keys {
				if _, e := s.db.RecordRequiredCheckHandoffAttempt(s.run.RunID, key, true); e != nil {
					return nil, false, e
				}
			}
			return transition("fixing")
		}
		if maxAttempts >= ciHandoffMaxDeliveryFailures {
			return block("Terminal required CI failure classification could not be delivered to the PM pane after 2 attempts: " + strings.Join(keys, ", "))
		}
		return transition("pr_watching")
	}
	judgment := ciPartition(records, "needs_user_judgment")
	if len(judgment) > 0 {
		actions := []string{}
		for _, row := range judgment {
			actions = append(actions, fmt.Sprintf("%s (%s): %s", row.CheckName, row.CheckURL, orText(valueOrZero(row.UserAction), "None")))
		}
		return block("Required CI needs user action: " + strings.Join(actions, "; "))
	}
	obsolete := ciPartition(records, "obsolete")
	if len(obsolete) > 0 {
		return block("Required CI failure was classified obsolete but still belongs to the current head: " + strings.Join(failureKeys(obsolete), ", "))
	}
	fixes := ciPartition(records, "valid_must_fix")
	if len(fixes) > 0 {
		if started := ciStarted(fixes); len(started) > 0 {
			return block("Required CI remains failed on the same head after an engineering remediation was started; a verified new feature-branch push was required: " + strings.Join(failureKeys(started), ", "))
		}
		keys := failureKeys(fixes)
		spent, e := s.db.BeginCIRemediation(s.run.RunID, keys, "fix", s.ciFixMaximum)
		if e != nil {
			if !runtimeFamily(e) {
				return nil, false, e
			}
			current, e := s.refreshCurrentRun()
			if e != nil {
				return nil, false, e
			}
			return block(fmt.Sprintf("Required CI engineering remediation reached its bounded limit (%s/%d)", strconv.Itoa(current.CIFixAttempts), s.ciFixMaximum))
		}
		s.current = spent
		delivered := false
		if s.handoffs != nil {
			var stop bool
			delivered, stop, e = s.dispatch("ci_fix", keys, md, false)
			if e != nil || stop {
				return s.current, true, e
			}
		}
		if !delivered {
			return block("Required CI engineering remediation was durably recorded, but its PM hand-off could not be delivered; restore the PM pane and re-enqueue for a new bounded attempt")
		}
		return transition("fixing")
	}
	retries := ciPartition(records, "retryable_external")
	if len(retries) == 0 {
		return s.current, false, nil
	}
	if started := ciStarted(retries); len(started) > 0 {
		return block("Required CI is still terminal after the bounded external retry: " + strings.Join(failureKeys(started), ", "))
	}
	checksByKey := map[string]RequiredCheck{}
	checksByRun := map[string][]RequiredCheck{}
	for _, c := range failed {
		checksByKey[c.FailureKey(r.HeadSHA)] = c
	}
	for _, c := range r.RequiredChecks {
		if target := s.ciClient.ActionsJobRef(c.URL, repo); target != nil {
			checksByRun[target.RunID] = append(checksByRun[target.RunID], c)
		}
	}
	sort.SliceStable(retries, func(i, j int) bool {
		return retries[i].Key < retries[j].Key
	})
	groups := map[string][]*store.CIFailure{}
	groupOrder := []string{}
	// Python sorts failure keys, then iterates the insertion-ordered group dict.
	for _, record := range retries {
		key := record.Key
		check := checksByKey[key]
		groupKey := key
		if runID := s.ciClient.ActionsRunID(check.URL, repo); runID != "" {
			groupKey = "actions:" + runID
		}
		if _, ok := groups[groupKey]; !ok {
			groupOrder = append(groupOrder, groupKey)
		}
		groups[groupKey] = append(groups[groupKey], record)
	}
	for _, groupKey := range groupOrder {
		group := groups[groupKey]
		record := group[0]
		keys := failureKeys(group)
		check := checksByKey[keys[0]]
		target := s.ciClient.ActionsJobRef(check.URL, repo)
		pending := false
		if target != nil {
			for _, sibling := range checksByRun[target.RunID] {
				if sibling.Bucket == "pending" {
					pending = true
					break
				}
			}
		}
		if pending {
			continue
		}
		var observation *ActionsJobObservation
		if s.ciValidator != nil {
			observation, e = s.ciValidator.ValidateCIRetry(s.current, r, check)
			if e != nil {
				return nil, false, e
			}
		}
		clear := func() error {
			if observation != nil && observation.Target != nil {
				var e error
				s.current, e = s.db.ClearCIRetryValidationUnavailable(s.run.RunID, s.prNumber(), r.HeadSHA, observation.Target.RunID)
				return e
			}
			return nil
		}
		if observation == nil || observation.State == Invalid {
			if e := clear(); e != nil {
				return nil, false, e
			}
			return block(fmt.Sprintf("Required CI retry target could not be verified for %s (%s); inspect the Actions run/repository/head association before re-enqueueing", record.CheckName, record.CheckURL))
		}
		if observation.State == TransientUnavailable {
			if observation.Target == nil {
				return block(fmt.Sprintf("Required CI retry target could not be identified for %s (%s)", record.CheckName, record.CheckURL))
			}
			reason := fmt.Sprintf("Required CI retry validation remained unavailable for 3 consecutive attempts for %s (%s). Restore GitHub CLI authentication/connectivity, verify the Actions run and PR head, then re-enqueue the issue. Last error: %s", record.CheckName, record.CheckURL, RedactFailureText(observation.Reason))
			result, e := s.db.RecordCIRetryValidationUnavailable(s.run.RunID, store.CIRetryUnavailable{PRNumber: s.prNumber(), HeadSHA: r.HeadSHA, ActionsRunID: observation.Target.RunID, LastError: RedactFailureText(observation.Reason), Maximum: CIRetryValidationMaxTransientFailures, BlockReason: reason, ExpectedStatus: s.current.Status, Metadata: md})
			if e != nil {
				return nil, false, e
			}
			s.current = result.Run
			if result.Applied && result.EnteredBlocked {
				s.notifyCommittedBlocked(s.current, reason)
			}
			return s.current, true, nil
		}
		if e := clear(); e != nil {
			return nil, false, e
		}
		if observation.State == HeadAdvanced {
			return transition("pr_watching")
		}
		if observation.State == AssociatedIncomplete {
			continue
		}
		spent, e := s.db.BeginCIRemediation(s.run.RunID, keys, "retry", s.ciRetryMaximum)
		if e != nil {
			if !runtimeFamily(e) {
				return nil, false, e
			}
			current, e := s.refreshCurrentRun()
			if e != nil {
				return nil, false, e
			}
			return block(fmt.Sprintf("Required CI external retry allowance is exhausted (%s/%d) for %s (%s)", strconv.Itoa(current.CIRetryAttempts), s.ciRetryMaximum, record.CheckName, record.CheckURL))
		}
		s.current = spent
		delivered := false
		if s.ciRerunner != nil {
			delivered, e = s.ciRerunner.RetryCI(spent, check, *observation)
			if e != nil {
				return nil, false, e
			}
		}
		if !delivered {
			return block(fmt.Sprintf("Required CI retry was recorded but GitHub could not start it for %s (%s); inspect the Actions run and re-enqueue after correcting access", record.CheckName, record.CheckURL))
		}
	}
	return transition("pr_watching")
}
