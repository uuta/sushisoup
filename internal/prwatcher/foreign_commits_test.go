package prwatcher

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func cleanBaseCheck() *pyjson.Object { return pyjson.O("foreign_commit_count", 0) }

const claimedAt = "2026-11-15T09:00:00.000000+00:00"

var prCommitsArgs = []string{"gh", "api", "--paginate", "--slurp", "repos/o/r/pulls/45/commits?per_page=100"}

func prCommit(sha, date string, parents int) *pyjson.Object {
	list := make([]any, parents)
	for i := range list {
		list[i] = pyjson.O("sha", "p")
	}
	return pyjson.O("sha", sha, "parents", list, "commit", pyjson.O("committer", pyjson.O("date", date)))
}

// baseCheckTest is a PR retargetable between develop and main whose run was
// claimed at claimedAt.
func baseCheckTest(t *testing.T) (*ciTest, *MockGitHub) {
	f := newCITest(t)
	fixtureSet(f.s.run, "created_at", claimedAt)
	fixtureSet(f.s.run, "parent_branch", "develop")
	f.s.reality.BaseBranch = "develop"
	c, g, _ := client(t)
	f.s.ciClient = *c
	return f, g
}
func (f *ciTest) noBaseCheck(firstClaim *time.Time) {
	f.db.EXPECT().QueuedFirstClaimTime(f.s.run.RunID).Return(firstClaim, nil).Once()
	f.db.EXPECT().ForeignCommitCheck("o/r", 12, 45, f.s.reality.HeadSHA, f.s.reality.BaseBranch).Return(nil, "", nil).Once()
}

// expectPRCommits serves the commit list and the re-read of the coordinate
// it was computed for.
func expectPRCommits(t *testing.T, g *MockGitHub, base string, commits ...*pyjson.Object) {
	page := make([]any, len(commits))
	for i, c := range commits {
		page[i] = c
	}
	expect(g, prCommitsArgs, 0, jsonText(t, []any{page}), "")
	expect(g, []string{"gh", "pr", "view", "45", "--repo", "o/r", "--json", "headRefOid,baseRefName"}, 0, jsonText(t, pyjson.O("headRefOid", "abcdef1234567", "baseRefName", base)), "")
}

// Only non-merge commits dated before the first claim count. Commits a base
// sync brings in are reachable from the base, so GitHub does not list them.
func TestForeignCommitsCountedOncePerCoordinate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		commits []*pyjson.Object
		foreign []any
	}{
		{"own_work", []*pyjson.Object{prCommit("own1", "2026-11-15T09:10:00Z", 1), prCommit("own2", "2026-11-15T10:00:00Z", 1)}, []any{}},
		{"base_sync_merge", []*pyjson.Object{prCommit("own1", "2026-11-15T09:10:00Z", 1), prCommit("sync", "2026-11-15T09:20:00Z", 2)}, []any{}},
		{"old_merge_ignored", []*pyjson.Object{prCommit("oldmerge", "2026-11-01T00:00:00Z", 2), prCommit("own1", "2026-11-15T09:10:00Z", 1)}, []any{}},
		{"wrong_base", []*pyjson.Object{prCommit("main1", "2026-11-01T00:00:00Z", 1), prCommit("main2", "2026-11-15T08:59:59+00:00", 1), prCommit("own1", "2026-11-15T09:10:00Z", 1)}, []any{"main1", "main2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, g := baseCheckTest(t)
			f.noBaseCheck(nil)
			expectPRCommits(t, g, "develop", tc.commits...)
			want := pyjson.O("pr_number", 45, "head_sha", f.s.reality.HeadSHA, "base_branch", "develop", "parent_branch", "develop", "run_created_at", "2026-11-15T09:00:00+00:00",
				"pr_commit_count", len(tc.commits), "foreign_commit_count", len(tc.foreign), "foreign_commit_shas", tc.foreign)
			record := f.db.EXPECT().RecordRunNotification("o/r", 12, store.RunEventForeignCommitCheck, mock.Anything).Run(func(_ string, _ int, _ string, payloadTyped store.WatcherEvent) {
				payload := fixtureJSON(payloadTyped)
				require.True(t, pyjson.Equal(fixtureJSON(fixtureAs[store.ForeignCommitObservation](want)), payload), pyjson.Repr(payload))
			}).Return(true, nil).Once()
			var blocked *pyjson.Object
			if len(tc.foreign) > 0 {
				reason := "PR #45 contains 2 non-merge commit(s) created before this run was claimed at 2026-11-15T09:00:00+00:00 (main1, main2). PR base is 'develop'; run parent_branch is 'develop'. The PR base may be wrong: change the PR base, or if these commits belong here, run `sushisoup resume o/r#12`."
				blocked = f.blocked(reason, func(md *pyjson.Object) { require.Empty(t, md.Fields) })
				f.db.ExpectedCalls[len(f.db.ExpectedCalls)-1].NotBefore(record)
			}
			row, stop, err := f.s.foreignCommits()
			require.NoError(t, err)
			require.Equal(t, blocked != nil, stop)
			require.Nil(t, f.s.baseCheckErr)
			if blocked != nil {
				requireFixture(t, blocked, row)
			}
		})
	}
}

// A recorded check is reused without GitHub. A positive check stops the run
// unless its own coordinate carries a resume confirmation. A pending resume is
// consumed by the coordinate observed first after it, clean or not.
func TestForeignCommitsRecordedCheck(t *testing.T) {
	for _, tc := range []struct {
		name, resume string
		count        int
		confirmed    any
		stop         bool
	}{
		{name: "clean", count: 0},
		{name: "unconfirmed", count: 2, stop: true},
		{name: "confirmed", count: 2, confirmed: "41"},
		{name: "resume_confirms", count: 2, resume: "42"},
		{name: "resume_consumed_by_clean", count: 0, resume: "42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := baseCheckTest(t)
			check := pyjson.O("pr_number", 45, "base_branch", "main", "parent_branch", "develop", "run_created_at", "2026-11-15T09:00:00+00:00", "foreign_commit_count", tc.count, "foreign_commit_shas", []any{"aaaaaaaaaaaaaaaa", "b"})
			if tc.confirmed != nil {
				check.Set("confirmed_by_resume", tc.confirmed)
			}
			f.s.reality.BaseBranch = "main"
			f.db.EXPECT().ForeignCommitCheck("o/r", 12, 45, f.s.reality.HeadSHA, "main").Return(fixtureAs[store.ForeignCommitObservation](check), tc.resume, nil).Once()
			if tc.resume != "" {
				want := check.Copy()
				want.Set("confirmed_by_resume", tc.resume)
				f.db.EXPECT().RecordRunNotification("o/r", 12, store.RunEventForeignCommitCheck, mock.Anything).Run(func(_ string, _ int, _ string, payloadTyped store.WatcherEvent) {
					payload := fixtureJSON(payloadTyped)
					require.True(t, pyjson.Equal(fixtureJSON(fixtureAs[store.ForeignCommitObservation](want)), payload), pyjson.Repr(payload))
				}).Return(true, nil).Once()
			}
			if tc.stop {
				f.blocked("PR #45 contains 2 non-merge commit(s) created before this run was claimed at 2026-11-15T09:00:00+00:00 (aaaaaaaaaaaa, b). PR base is 'main'; run parent_branch is 'develop'. The PR base may be wrong: change the PR base, or if these commits belong here, run `sushisoup resume o/r#12`.", nil)
			}
			_, stop, err := f.s.foreignCommits()
			require.NoError(t, err)
			require.Equal(t, tc.stop, stop)
		})
	}
}

// An unavailable or unusable commit list is not a pass: nothing is recorded,
// the pass continues, and only ready_to_merge waits for a later pass.
func TestForeignCommitsUnavailable(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"api_failure", "gh api PR commits for o/r#45 failed (exit 1): rate limited"},
		{"bad_date", "PR commit own1 has no usable commit date"},
		{"retargeted_during_fetch", "PR #45 head/base changed while its commits were fetched (abcdef1234567 on develop -> abcdef1234567 on main)"},
		{"no_claim_time", "run has no usable created_at"},
		{"no_base", "GitHub reported no PR head SHA or base branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, g := baseCheckTest(t)
			switch tc.name {
			case "api_failure":
				f.noBaseCheck(nil)
				expect(g, prCommitsArgs, 1, "", "rate limited")
			case "bad_date":
				f.noBaseCheck(nil)
				expectPRCommits(t, g, "develop", prCommit("own1", "yesterday", 1))
			case "retargeted_during_fetch":
				f.noBaseCheck(nil)
				expectPRCommits(t, g, "main", prCommit("own1", "2026-11-15T09:10:00Z", 1))
			case "no_claim_time":
				f.noBaseCheck(nil)
				fixtureDelete(f.s.run, "created_at")
			case "no_base":
				f.s.reality.BaseBranch = ""
			}
			row, stop, err := f.s.foreignCommits()
			require.NoError(t, err)
			require.False(t, stop)
			require.Same(t, f.s.current, row)
			require.EqualError(t, f.s.baseCheckErr, tc.want)
		})
	}
}

// The full pass keeps watching instead of entering ready_to_merge, and says why.
func TestForeignCommitsUnavailableHoldsReady(t *testing.T) {
	f := endFixture(t)
	fixtureSet(f.s.run, "created_at", claimedAt)
	f.s.reality.BaseBranch = "main"
	c, g, _ := client(t)
	f.s.ciClient = *c
	f.noBaseCheck(nil)
	expect(g, prCommitsArgs, 1, "", "rate limited")
	endRows(f, nil, nil)
	want := endTransition(f, "pr_watching", func(md *pyjson.Object) { endAssertMetadata(t, endMetadata(f, 0, nil, 0), md) })
	endRun(t, f, want)
	require.Equal(t, "WARN: foreign commit check for PR #45 unavailable; holding ready_to_merge for o/r#12: RuntimeError: gh api PR commits for o/r#45 failed (exit 1): rate limited\n", f.s.stderr.(*bytes.Buffer).String())
}

// A positive check stops a pass that would otherwise enter ready_to_merge,
// before any CI or review bookkeeping.
func TestForeignCommitsBlockReadyPass(t *testing.T) {
	f := endFixture(t)
	fixtureSet(f.s.run, "parent_branch", "develop")
	f.s.reality.BaseBranch = "develop"
	check := pyjson.O("pr_number", 45, "base_branch", "develop", "parent_branch", "develop", "run_created_at", claimedAt, "foreign_commit_count", 100, "foreign_commit_shas", []any{"c1"})
	f.db.EXPECT().ForeignCommitCheck("o/r", 12, 45, f.s.reality.HeadSHA, "develop").Return(fixtureAs[store.ForeignCommitObservation](check), "", nil).Once()
	blocked := endBlocked(f, foreignCommitsReason(fixtureAs[store.ForeignCommitObservation](check), "o/r", 12), nil)
	endRun(t, f, blocked)
	require.Contains(t, blocked.Get("block_reason"), "contains 100 non-merge commit(s)")
}

func TestForeignCommitCutoffForQueuedAndHistoricalRuns(t *testing.T) {
	t0, err := time.Parse(time.RFC3339, "2026-11-15T08:00:00Z")
	require.NoError(t, err)
	t1 := t0.Add(time.Hour)
	commits := []*pyjson.Object{
		prCommit("while-queued", "2026-11-15T08:30:00Z", 1),
		prCommit("before-reclaim", "2026-11-15T09:30:00Z", 1),
	}
	for _, tc := range []struct {
		name   string
		first  *time.Time
		cutoff time.Time
		shas   []string
	}{
		{name: "queued and reclaimed", first: &t1, cutoff: t1, shas: []string{"while-queued"}},
		{name: "historical without enqueue history", cutoff: t0, shas: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, github := baseCheckTest(t)
			f.s.run.CreatedAt = t0.Format(time.RFC3339)
			f.s.run.RunID = "run-id"
			f.db.EXPECT().QueuedFirstClaimTime(f.s.run.RunID).Return(tc.first, nil).Once()
			expectPRCommits(t, github, "develop", commits...)
			check, err := f.s.checkForeignCommits("o/r", 45)
			require.NoError(t, err)
			require.Equal(t, store.PythonTimestamp(tc.cutoff), check.RunCreatedAt)
			require.Equal(t, len(tc.shas), check.ForeignCommitCount)
			require.Equal(t, tc.shas, check.ForeignCommitSHAs)
		})
	}
}
