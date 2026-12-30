package prwatcher

import (
	"fmt"
	"io"
	"math/big"
	"os"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/store"
)

type CommitVerifier interface {
	VerifyAddressedCommit(string, int, string, string, string) (string, error)
}
type RealityFetcher interface {
	FetchPRReality(string, int, int) (PRReality, error)
}
type PassDependencies struct {
	FetchIssueContract func(string, int) (string, string, error)
	DB                 Store
	Fetch              RealityFetcher
	Repositories       map[string]config.Repository
	Handoffs           Handoffs
	Notifier           Notifier
	Validator          CommentValidator
	Verifier           CommitVerifier
	CIRetry            CIRetryValidator
	CIRerun            CIRerunner
	CIClient           Client
	Now                func() time.Time
	Stderr             io.Writer
}

// Attention mirrors app.issue_labels.attention_from_pr_reality.
func Attention(r PRReality) store.IssueAttention {
	failed, conflict := false, false
	review := pointer(false)
	if r.Exists && !r.Merged && !r.Closed {
		for _, c := range r.RequiredChecks {
			failed = failed || c.Bucket == "fail" || c.Bucket == "cancel"
		}
		conflict = r.Mergeable == "CONFLICTING"
		if r.MustFixReviewComments {
			review = pointer(true)
		} else if r.ReviewThreadsError != "" {
			review = nil
		} else {
			resolved := map[string]bool{}
			for _, th := range r.ReviewThreads {
				if th.IsResolved {
					for _, id := range th.CommentIDs {
						resolved[id.String()] = true
					}
				}
			}
			for _, c := range r.ReviewComments {
				if c.Source == "inline" {
					id, _ := c.GitHubCommentID()
					if id == nil || !resolved[id.String()] {
						review = pointer(true)
					}
				}
			}
		}
	}
	return store.IssueAttention{CIFailed: failed, Conflict: conflict, Review: review}
}

func (d PassDependencies) reconcile(run *store.WatcherRun, r PRReality) (*store.WatcherRun, error) {
	s := newReconcileState(run, r, d.DB, d.Handoffs, d.Notifier, d.Stderr)
	if cfg, ok := d.Repositories[run.Repository]; ok {
		s.requiredReviewers = cfg.RequiredReviewers
		s.prReviewFixMaximum = cfg.PRReviewFixMaxRounds
		s.ciFixMaximum = cfg.CIFixMaxAttempts
		s.ciRetryMaximum = cfg.CIRetryMaxAttempts
	}
	s.commentValidator = d.Validator
	s.addressedVerifier = d.Verifier
	s.ciValidator = d.CIRetry
	s.ciRerunner = d.CIRerun
	s.ciClient = d.CIClient
	if !run.HasWritableIssue() && len(r.RequiredChecks) == 0 {
		created, err := time.Parse(time.RFC3339Nano, r.CreatedAt)
		s.noExternalChecks = err == nil && !d.Now().Before(created.Add(15*time.Minute))
	}
	return s.reconcile()
}

// CheckOnce records verified conditions before making workflow decisions.
func CheckOnce(d PassDependencies) ([]*store.WatcherRun, error) {
	if d.Stderr == nil {
		d.Stderr = os.Stderr
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	rows, e := d.DB.ListPRWatchRuns()
	if e != nil {
		return nil, e
	}
	updated := []*store.WatcherRun{}
	for _, run := range rows {
		repo := run.Repository
		issue := run.Issue
		firstClaim := run.FirstClaimAt
		if run.PRNumber == nil {
			row, e := d.reconcile(run, PRReality{PRNumber: "0"})
			if e != nil {
				return nil, e
			}
			updated = append(updated, row)
			continue
		}
		pr := *run.PRNumber
		threshold := 4
		if cfg, ok := d.Repositories[repo]; ok {
			threshold = cfg.ReviewImportanceThreshold
		}
		observedAt := store.PythonTimestamp(d.Now())
		reality, e := d.Fetch.FetchPRReality(repo, pr, threshold)
		if e != nil {
			if !runtimeFamily(e) {
				return nil, e
			}
			fmt.Fprintf(d.Stderr, "WARN: deferring PR watch for %s#%d: %s\n", repo, issue, e)
			continue
		}
		if !run.HasWritableIssue() && !reality.Merged && !reality.Closed && reality.ChecksReadFailed {
			fmt.Fprintf(d.Stderr, "WARN: deferring PR watch for run %s: checks read was unverified\n", run.RunID)
			continue
		}
		owned := reality.Exists && equalPR(integerIdentity(reality.PRNumber), run.PRNumber) && reality.HeadBranch == run.Branch
		absent := !reality.Exists && equalPR(integerIdentity(reality.PRNumber), run.PRNumber)
		if run.HasWritableIssue() && (owned || absent) {
			var row *store.WatcherRun
			var applied bool
			e = safeNotify(func() error {
				var err error
				row, applied, err = d.DB.RecordIssueLabelProjectionObservation(run.RunID, run.Status, pr, run.Branch, observedAt, store.IssueLabelProjection{HeadSHA: &reality.HeadSHA, Attention: pointer(Attention(reality)), ObservedAt: &observedAt})
				return err
			})
			if e != nil {
				fmt.Fprintf(d.Stderr, "WARN: deferring PR watch for %s#%d: could not persist verified label conditions (%s: %s)\n", repo, issue, watcherrors.Class(e), e)
				continue
			}
			if !applied {
				continue
			}
			run = row
		}
		run, e = d.observeIssueContract(run, repo, issue, owned && !reality.Merged && !reality.Closed)
		if e != nil {
			fmt.Fprintf(d.Stderr, "WARN: deferring PR watch for %s#%d: issue contract: %s\n", repo, issue, e)
			continue
		}
		if run == nil || run.Status == "ready" {
			continue
		}
		if run.Status == "blocked" && !reality.Merged {
			continue
		}
		// Projection and contract writes return rows without list-only claim history.
		run.FirstClaimAt = firstClaim
		row, e := d.reconcile(run, reality)
		if e != nil {
			return nil, e
		}
		updated = append(updated, row)
	}
	return updated, nil
}

func integerIdentity(s string) *big.Int { n, _ := new(big.Int).SetString(s, 10); return n }
