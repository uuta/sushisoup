package escape

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/store"
)

func fixtureRecord() store.EscapeRecord {
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return store.EscapeRecord{WorkRecordID: "work", Repo: "o/r", Issue: 12, PR: 34, BaseBranch: "release/v1", MergeCommitSHA: strings.Repeat("b", 40), LandingSHAs: []string{strings.Repeat("a", 40), strings.Repeat("b", 40)}, MergedAt: at, WindowEndsAt: at.Add(48 * time.Hour)}
}
func fixtureCommit(message string, at time.Time) Commit {
	var c Commit
	c.SHA = strings.Repeat("c", 40)
	c.URL = "https://github.com/o/r/commit/" + c.SHA
	c.Commit.Message = message
	c.Commit.Committer.Date = at
	return c
}
func TestDetectCommitFixtures(t *testing.T) {
	r := fixtureRecord()
	at := r.MergedAt.Add(time.Hour)
	for _, tc := range []struct{ message, kind string }{
		{"undo\n\nThis reverts commit " + r.LandingSHAs[0] + ".", "revert"},
		{"This reverts commit " + r.LandingSHAs[1] + ".", "revert"},
		{"Revert fix (#40)\n\nReverts o/r#34", "revert"},
		{"Reverts O/R#34\r\n", "revert"},
		{"follow up #34", "follow_up"}, {"fix #12", "follow_up"},
		{"revert", ""}, {"maybe revert #34 later", "follow_up"},
		{"fix #340", ""}, {"Reverts o/r#340", ""},
		{"This reverts commit " + strings.Repeat("d", 40) + ". #34", "follow_up"},
		{"Reverts other/r#34", "follow_up"},
		{"This reverts commit " + r.LandingSHAs[0] + "f", ""},
	} {
		t.Run(tc.message, func(t *testing.T) {
			out := Detect(r, []Commit{fixtureCommit(tc.message, at)}, nil)
			if tc.kind == "" {
				require.Empty(t, out)
				return
			}
			require.Len(t, out, 1)
			require.Equal(t, tc.kind, out[0].Kind)
			require.NotEmpty(t, out[0].EvidenceURL)
			require.NotNil(t, out[0].EvidenceCommitSHA)
		})
	}
	for _, at := range []time.Time{r.WindowEndsAt.Add(time.Second)} {
		require.Empty(t, Detect(r, []Commit{fixtureCommit("fix #34", at)}, nil))
	}
	for _, date := range []time.Time{r.MergedAt, r.MergedAt.Add(-2 * time.Second)} {
		out := Detect(r, []Commit{fixtureCommit("This reverts commit "+r.LandingSHAs[0]+".", date)}, nil)
		require.Len(t, out, 1)
		require.Equal(t, "revert", out[0].Kind)
	}
	c := fixtureCommit("fix #34", at)
	c.SHA = r.LandingSHAs[1]
	require.Empty(t, Detect(r, []Commit{c}, nil))
	require.Len(t, Detect(r, []Commit{fixtureCommit("fix #34", at.Add(6*time.Second))}, nil), 1)
	require.Len(t, Detect(r, []Commit{fixtureCommit("fix #34", r.WindowEndsAt)}, nil), 1)
}
func TestReopenedEventFixtures(t *testing.T) {
	r := fixtureRecord()
	at := r.MergedAt.Add(time.Hour)
	events := []Event{{Event: "closed", URL: "closed", CreatedAt: at}, {Event: "reopened", URL: "old", CreatedAt: r.MergedAt}, {Event: "reopened", URL: "new", CreatedAt: at}, {Event: "reopened", URL: "late", CreatedAt: r.WindowEndsAt.Add(time.Second)}}
	out := Detect(r, nil, events)
	require.Equal(t, []store.EscapeObservation{{Kind: "issue_reopened", EvidenceURL: "new"}}, out)
	require.Empty(t, Detect(r, nil, nil), "a never-closed issue has no reopened event")
	for _, status := range []string{"ahead", "identical", "", "unknown"} {
		require.False(t, Dropped(status))
	}
	require.True(t, Dropped("behind"))
	require.True(t, Dropped("diverged"))
}
