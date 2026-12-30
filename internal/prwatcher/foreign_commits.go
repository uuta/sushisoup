package prwatcher

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

const foreignCommitsShown = 10

// foreignCommits stops a PR whose commits predate the run's first claim. Such
// commits are reachable from the PR head but not from its base, which means the
// PR targets the wrong base. Base syncs bring only commits reachable from the
// base, so GitHub omits them from the PR commit list. Each PR number/head/base
// is checked once. A resume confirms only the coordinate first observed after
// it; that coordinate records the confirmation on its own check.
func (s *reconcileState) foreignCommits() (*store.WatcherRun, bool, error) {
	repo, issue := s.coordinates()
	r := s.reality
	pr, err := strconv.Atoi(r.PRNumber)
	if err != nil {
		return nil, true, reviewprotocol.NewError(reviewprotocol.ClassOverflowError, err.Error())
	}
	if r.HeadSHA == "" || r.BaseBranch == "" {
		s.baseCheckErr = runtimeError("GitHub reported no PR head SHA or base branch")
		return s.current, false, nil
	}
	check, resume, err := s.db.ForeignCommitCheck(repo, issue, pr, r.HeadSHA, r.BaseBranch)
	if err != nil {
		return nil, true, err
	}
	if check == nil {
		check, err = s.checkForeignCommits(repo, pr)
		if err != nil {
			// Not a pass: decisions withholds only ready_to_merge until a later
			// pass completes the check.
			s.baseCheckErr = err
			return s.current, false, nil
		}
		if _, err = s.db.RecordRunNotification(repo, issue, store.RunEventForeignCommitCheck, check); err != nil {
			return nil, true, err
		}
	}
	switch {
	case resume != "":
		// This coordinate consumes the resume, clean or not, so a coordinate
		// observed later cannot claim it.
		confirmed := *check
		confirmed.ConfirmedByResume = resume
		if _, err = s.db.RecordRunNotification(repo, issue, store.RunEventForeignCommitCheck, &confirmed); err != nil {
			return nil, true, err
		}
		return s.current, false, nil
	case check.ForeignCommitCount == 0, check.ConfirmedByResume != "":
		return s.current, false, nil
	}
	row, err := s.blocked(foreignCommitsReason(check, repo, issue), &store.WatcherMetadata{})
	return row, true, err
}

func (s *reconcileState) checkForeignCommits(repo string, pr int) (*store.ForeignCommitObservation, error) {
	firstClaim, err := s.db.QueuedFirstClaimTime(s.run.RunID)
	if err != nil {
		return nil, err
	}
	var claimed time.Time
	if firstClaim == nil {
		var ok bool
		claimed, ok = parseTimestamp(s.run.CreatedAt)
		if !ok {
			return nil, runtimeError("run has no usable created_at")
		}
	} else {
		claimed = *firstClaim
	}
	commits, err := s.ciClient.FetchPRCommits(repo, pr)
	if err != nil {
		return nil, err
	}
	// The commit list is computed for the PR's live head and base. Bind it to
	// the observed coordinate, or a retarget during the fetch would store one
	// base's result under the other.
	head, base, err := s.ciClient.FetchPRHeadBase(repo, pr)
	if err != nil {
		return nil, err
	}
	if head != s.reality.HeadSHA || base != s.reality.BaseBranch {
		return nil, runtimeError("PR #%d head/base changed while its commits were fetched (%s on %s -> %s on %s)", pr, s.reality.HeadSHA, s.reality.BaseBranch, head, base)
	}
	foreign, err := commitsBefore(commits, claimed)
	if err != nil {
		return nil, err
	}
	return &store.ForeignCommitObservation{PRNumber: pr, HeadSHA: s.reality.HeadSHA, BaseBranch: s.reality.BaseBranch,
		ParentBranch: s.run.ParentBranch, RunCreatedAt: store.PythonTimestamp(claimed), PRCommitCount: len(commits),
		ForeignCommitCount: len(foreign), ForeignCommitSHAs: foreign[:min(len(foreign), foreignCommitsShown)]}, nil
}

// commitsBefore returns non-merge commits whose commit date precedes claimed.
func commitsBefore(commits []*pyjson.Object, claimed time.Time) ([]string, error) {
	foreign := []string{}
	for _, c := range commits {
		sha := text(c.Get("sha"))
		if parents, _ := c.Get("parents").([]any); len(parents) > 1 {
			continue
		}
		committer, _ := objectOrEmpty(c.Get("commit")).Get("committer").(*pyjson.Object)
		date, ok := parseTimestamp(objectOrEmpty(committer).Get("date"))
		if !ok {
			return nil, runtimeError("PR commit %s has no usable commit date", firstRunes(sha, 12))
		}
		if date.Before(claimed) {
			foreign = append(foreign, sha)
		}
	}
	return foreign, nil
}

func foreignCommitsReason(check *store.ForeignCommitObservation, repo string, issue int) string {
	shas := check.ForeignCommitSHAs
	short := make([]string, len(shas))
	for i, sha := range shas {
		short[i] = firstRunes(sha, 12)
	}
	return fmt.Sprintf("PR #%s contains %s non-merge commit(s) created before this run was claimed at %s (%s). PR base is %s; run parent_branch is %s. The PR base may be wrong: change the PR base, or if these commits belong here, run `sushisoup resume %s#%d`.",
		pyjson.Str(check.PRNumber), pyjson.Str(check.ForeignCommitCount), check.RunCreatedAt, strings.Join(short, ", "),
		pyjson.Repr(check.BaseBranch), pyjson.Repr(check.ParentBranch), repo, issue)
}
