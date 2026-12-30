package agentrun

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

func TestParseObservation(t *testing.T) {
	note := `{"summary":" Merge duplicate parsers ","location":"internal/a/a.go parse()","concern":"two copies","benefit":"one owner"}`
	got, err := parseObservation(note, true)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(pyjson.O("summary", "Merge duplicate parsers", "location", "internal/a/a.go parse()", "concern", "two copies", "benefit", "one owner"), got))

	got, err = parseObservation(`{"summary":"s","location":"l","concern":"c","benefit":"b","existing_issue":12}`, true)
	require.NoError(t, err)
	require.Equal(t, 12, got.Get("existing_issue"))

	got, err = parseObservation("", false)
	require.NoError(t, err)
	require.Nil(t, got)

	for name, raw := range map[string]string{
		"not-json":        "{",
		"not-object":      `["s"]`,
		"unknown-key":     `{"summary":"s","location":"l","concern":"c","benefit":"b","fix":"now"}`,
		"missing-benefit": `{"summary":"s","location":"l","concern":"c"}`,
		"blank-summary":   `{"summary":"  ","location":"l","concern":"c","benefit":"b"}`,
		"issue-string":    `{"summary":"s","location":"l","concern":"c","benefit":"b","existing_issue":"12"}`,
		"issue-zero":      `{"summary":"s","location":"l","concern":"c","benefit":"b","existing_issue":0}`,
		"issue-fraction":  `{"summary":"s","location":"l","concern":"c","benefit":"b","existing_issue":1.5}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseObservation(raw, true)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}

// The observation travels in the submission details; a malformed one is a
// usage error that records nothing, so the Engineer can resubmit.
func TestEngineerObservationDetails(t *testing.T) {
	t.Run("recorded", func(t *testing.T) {
		f := newEngineerFixture(t)
		f.o.values["observation"] = `{"summary":"s","location":"l","concern":"c","benefit":"b","existing_issue":4}`
		f.db.EXPECT().SubmitEngineer(mock.MatchedBy(func(a store.EngineerReport) bool {
			return pyjson.Equal(pyjson.O("observation", pyjson.O("summary", "s", "location", "l", "concern", "c", "benefit", "b", "existing_issue", 4)), fixtureDecode(a.Details))
		}), true).Return(fixtureRow[store.EngineerAcknowledgment](t, pyjson.O("submission_id", "accepted", "payload_sha256", "digest", "result_kind", "candidate")), false, nil).Once()
		var out, errout bytes.Buffer
		report, err := parseEngineerFixtureReport(f.o, 1)
		require.NoError(t, err)
		require.Zero(t, engineer(f.db, report, f.tree, f.d, runnotify.Notifier{}, &out, &errout), errout.String())
		require.Contains(t, out.String(), `"acknowledged": true`)
	})
	t.Run("malformed", func(t *testing.T) {
		f := newEngineerFixture(t)
		f.o.values["observation"] = `{"summary":"s"}`
		var out, errout bytes.Buffer
		args := append(engineerArguments(), "--observation", f.o.values["observation"])
		require.Equal(t, 2, Run("engineer-result", args, f.tree, f.d, &out, &errout))
		require.Empty(t, out.String())
		require.Contains(t, errout.String(), "ERROR: Engineer result NOT recorded: --observation location must be a non-empty string")
	})
}
