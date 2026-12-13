package prwatcher

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestBlockedClosedIssueCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, prState, issueState string
		obsErr, readErr, stale             bool
		want                               string
	}{
		{name: "no-pr", outcome: "no_matching_pr", issueState: "CLOSED", want: "cancelled"},
		{name: "closed-pr", outcome: "not_merged", prState: "closed", issueState: "CLOSED", want: "cancelled"},
		{name: "open-pr", outcome: "not_merged", prState: "open", issueState: "CLOSED"},
		{name: "merged", outcome: "merged", issueState: "CLOSED", want: "done"},
		{name: "ambiguous", outcome: "ambiguous_pr", issueState: "CLOSED"},
		{name: "mismatch", outcome: "pr_coordinates_mismatch", issueState: "CLOSED"},
		{name: "reopened", outcome: "issue_reopened_after_merge", issueState: "CLOSED"},
		{name: "unverified", outcome: "issue_link_unverified", issueState: "CLOSED"},
		{name: "merge-error", obsErr: true, issueState: "CLOSED"},
		{name: "open-issue", outcome: "no_matching_pr", issueState: "OPEN"},
		{name: "issue-read-failure", outcome: "no_matching_pr", readErr: true},
		{name: "stale", outcome: "no_matching_pr", issueState: "CLOSED", stale: true, want: "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, o, n := NewMockStore(t), NewMockMergeObserver(t), NewMockNotifier(t)
			run := mergeRun()
			run.Set("status", "blocked")
			evidence := pyjson.O("outcome", tc.outcome, "pr_state", tc.prState, "pr_number", 45)
			var obsErr, readErr error
			if tc.obsErr {
				obsErr = runtimeError("offline")
			}
			if tc.readErr {
				readErr = runtimeError("offline")
			}
			db.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			observe := o.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.MergeObservation](evidence), obsErr).Once()
			var read *mock.Call
			if tc.outcome == "no_matching_pr" || (tc.outcome == "not_merged" && tc.prState == "closed") {
				read = o.EXPECT().IssueStates("o/r", []int{12}).Return(map[int]string{12: tc.issueState}, readErr).Once().NotBefore(observe)
			}
			var result *pyjson.Object
			if tc.want != "" {
				result = run.Copy()
				result.Set("status", tc.want)
				if tc.stale {
					result = nil
				}
				if tc.want == "done" {
					db.EXPECT().CompleteObservedMerge(fixtureMatch[*store.WatcherRun](run), 45, fixtureMatch[*store.MergeObservation](evidence)).Return(fixtureAs[store.WatcherRun](result), nil).Once()
					n.EXPECT().Done(fixtureMatch[*store.WatcherRun](run)).Return(true, nil).Once()
				} else {
					db.EXPECT().CancelClosedIssue(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.WatcherRun](result), nil).Once().NotBefore(read)
				}
			}
			rows, err := ReconcileMerges(db, map[string]config.Repository{"o/r": {Enabled: true}}, o, n, &bytes.Buffer{})
			require.NoError(t, err)
			if result == nil {
				require.Empty(t, rows)
			} else {
				require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{result}), rows)
			}
		})
	}
}

func TestIssueStatesBatching(t *testing.T) {
	for _, count := range []int{1, 100, 101, 205} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			g := NewMockMergeGitHub(t)
			numbers := make([]int, count)
			for i := range numbers {
				numbers[i] = i + 1
			}
			calls := 0
			g.EXPECT().Run(mock.Anything).RunAndReturn(func(args []string) gh.Result {
				require.Equal(t, []string{"api", "graphql", "-f"}, args[:3])
				query := args[3]
				require.Contains(t, query, `repository(owner:"o",name:"r")`)
				data := pyjson.O()
				end := (calls + 1) * 100
				if end > count {
					end = count
				}
				for _, number := range numbers[calls*100 : end] {
					require.Contains(t, query, fmt.Sprintf("i%d:issue(number:%d){state}", number, number))
					data.Set(fmt.Sprintf("i%d", number), pyjson.O("state", "CLOSED"))
				}
				require.Equal(t, end-calls*100, strings.Count(query, "issue(number:"))
				calls++
				raw, err := pyjson.Encode(pyjson.O("data", pyjson.O("repository", data)), 0)
				require.NoError(t, err)
				return gh.Result{Out: string(raw)}
			}).Times((count + 99) / 100)
			states, err := (&MergeClient{GitHub: g}).IssueStates("o/r", numbers)
			require.NoError(t, err)
			require.Len(t, states, count)
		})
	}
}

func TestIssueStatesFailWholeRepository(t *testing.T) {
	for _, raw := range []string{`broken`, `{"errors":[{"message":"no"}]}`, `{"data":{"repository":null}}`, `{"data":{"repository":{"i101":null}}}`, `{"data":{"repository":{"i101":{"state":"UNKNOWN"}}}}`} {
		t.Run(raw, func(t *testing.T) {
			g := NewMockMergeGitHub(t)
			numbers := make([]int, 101)
			first := pyjson.O()
			for i := range numbers {
				numbers[i] = i + 1
				if i < 100 {
					first.Set(fmt.Sprintf("i%d", i+1), pyjson.O("state", "CLOSED"))
				}
			}
			encoded, err := pyjson.Encode(pyjson.O("data", pyjson.O("repository", first)), 0)
			require.NoError(t, err)
			a := g.EXPECT().Run(mock.Anything).Return(gh.Result{Out: string(encoded)}).Once()
			g.EXPECT().Run(mock.Anything).Return(gh.Result{Out: raw}).Once().NotBefore(a)
			states, err := (&MergeClient{GitHub: g}).IssueStates("o/r", numbers)
			require.Error(t, err)
			require.Nil(t, states)
		})
	}
}

func TestBlockedIssuesGroupedByRepository(t *testing.T) {
	db, o := NewMockStore(t), NewMockMergeObserver(t)
	one, two, open, other, disabled := mergeRun(), mergeRun(), mergeRun(), mergeRun(), mergeRun()
	for _, r := range []*pyjson.Object{one, two, open, other, disabled} {
		r.Set("status", "blocked")
	}
	two.Set("github_issue_number", 13)
	open.Set("github_issue_number", 14)
	other.Set("repository_full_name", "o/other")
	disabled.Set("repository_full_name", "o/disabled")
	db.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{one, two, open, other, disabled}), nil).Once()
	for _, r := range []*pyjson.Object{one, two, other} {
		o.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](r)).Return(fixtureAs[store.MergeObservation](pyjson.O("outcome", "no_matching_pr")), nil).Once()
	}
	o.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](open)).Return(fixtureAs[store.MergeObservation](pyjson.O("outcome", "not_merged", "pr_state", "open")), nil).Once()
	o.EXPECT().IssueStates("o/r", []int{12, 13}).Return(nil, runtimeError("offline")).Once()
	o.EXPECT().IssueStates("o/other", []int{12}).Return(map[int]string{12: "CLOSED"}, nil).Once()
	db.EXPECT().CancelClosedIssue(fixtureMatch[*store.WatcherRun](other)).Return(fixtureAs[store.WatcherRun](other), nil).Once()
	rows, err := ReconcileMerges(db, map[string]config.Repository{"o/r": {Enabled: true}, "o/other": {Enabled: true}, "o/disabled": {Enabled: false}}, o, nil, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{other}), rows)
}

func TestBlockedIssueStatesOnlyEligibleRepository(t *testing.T) {
	db, o := NewMockStore(t), NewMockMergeObserver(t)
	eligible, open, other := mergeRun(), mergeRun(), mergeRun()
	for _, run := range []*pyjson.Object{eligible, open, other} {
		run.Set("status", "blocked")
	}
	open.Set("github_issue_number", 13)
	other.Set("repository_full_name", "o/other")
	db.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{eligible, open, other}), nil).Once()
	o.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](eligible)).Return(fixtureAs[store.MergeObservation](pyjson.O("outcome", "no_matching_pr")), nil).Once()
	for _, run := range []*pyjson.Object{open, other} {
		o.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.MergeObservation](pyjson.O("outcome", "not_merged", "pr_state", "open")), nil).Once()
	}
	o.EXPECT().IssueStates("o/r", []int{12}).Return(map[int]string{12: "CLOSED"}, nil).Once()
	db.EXPECT().CancelClosedIssue(fixtureMatch[*store.WatcherRun](eligible)).Return(fixtureAs[store.WatcherRun](eligible), nil).Once()
	rows, err := ReconcileMerges(db, map[string]config.Repository{"o/r": {Enabled: true}, "o/other": {Enabled: true}}, o, nil, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{eligible}), rows)
}
