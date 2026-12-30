package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/store"
)

type rejectEvidenceNetwork struct{ t *testing.T }

func (r rejectEvidenceNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	r.t.Error("run-evidence attempted HTTP")
	return nil, errors.New("network disabled")
}

func TestRunEvidenceOffline(t *testing.T) {
	// Any GitHub executable invocation leaves a sentinel, and HTTP fails the test.
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "github-called")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n: > '"+sentinel+"'\nexit 99\n"), 0700))
	t.Setenv("PATH", dir)
	previous := http.DefaultTransport
	http.DefaultTransport = rejectEvidenceNetwork{t}
	t.Cleanup(func() { http.DefaultTransport = previous })
	db := newMockevidenceStore(t)
	raw := json.RawMessage(`{"repository":"o/r","issue_number":1,"generations":[{"issue_snapshot":null,"planning_events":[{"kind":"planning_competition","payload":{"final_action":"handoff_engineer"}}],"submitted_head_sha":"submitted","merged_head_sha":"merged","window_closed":false}]}`)
	db.EXPECT().ResolveRun(mock.Anything, "", "o/r", 1).Return(store.LauncherRun{ID: "selected-run"}, nil).Once()
	db.EXPECT().RunEvidence(mock.Anything, "selected-run").Return(raw, nil).Once()
	db.EXPECT().Close().Once()
	var out, errout bytes.Buffer
	code := runEvidence([]string{"--repo", "o/r", "--issue", "1"}, &out, &errout, func() (openEvidenceStore, bool) {
		return func(context.Context) (evidenceStore, error) { return db, nil }, true
	})
	require.Equal(t, 0, code, errout.String())
	require.JSONEq(t, string(raw), out.String())
	_, err := os.Stat(sentinel)
	require.True(t, os.IsNotExist(err), "GitHub client was called")
}

func TestRunEvidenceArgumentsAndErrors(t *testing.T) {
	for _, args := range [][]string{nil, {"--repo", "bad", "--issue", "1"}, {"--repo", "o/r", "--issue", "0"}, {"--repo", "o/r", "--issue", "1", "extra"}} {
		var out bytes.Buffer
		require.Equal(t, 2, runEvidence(args, &out, &out, func() (openEvidenceStore, bool) { t.Fatal("invalid flags configured DB"); return nil, false }))
	}
	var out bytes.Buffer
	require.Equal(t, 1, runEvidence([]string{"--repo", "o/r", "--issue", "1"}, &out, &out, func() (openEvidenceStore, bool) {
		return func(context.Context) (evidenceStore, error) { return nil, errors.New("credential") }, true
	}))
	require.NotContains(t, out.String(), "credential")
}

func TestRunEvidenceSelector(t *testing.T) {
	a := store.LauncherRun{ID: "11111111-1111-4111-8111-111111111111", Parent: "main", Branch: "feat/1", Run: store.Run{Status: "blocked"}}
	b := store.LauncherRun{ID: "22222222-2222-4222-8222-222222222222", Parent: "develop", Branch: "feat/1-22222222", Run: store.Run{Status: "done"}}
	for _, tc := range []struct {
		id  string
		err error
	}{
		{"", store.AmbiguousRuns("o/r", 1, []store.LauncherRun{a, b})},
		{a.ID, errors.New("the supplied run does not belong to the supplied issue")},
		{b.ID, nil},
	} {
		db := newMockevidenceStore(t)
		db.EXPECT().ResolveRun(mock.Anything, tc.id, "o/r", 1).Return(b, tc.err).Once()
		db.EXPECT().Close().Once()
		args := []string{"--repo", "o/r", "--issue", "1"}
		if tc.id != "" {
			args = append(args, "--run", tc.id)
		}
		if tc.err == nil {
			db.EXPECT().RunEvidence(mock.Anything, b.ID).Return(json.RawMessage(`{"generations":[]}`), nil).Once()
		}
		var out, errout bytes.Buffer
		code := runEvidence(args, &out, &errout, func() (openEvidenceStore, bool) {
			return func(context.Context) (evidenceStore, error) { return db, nil }, true
		})
		if tc.err == nil {
			require.Zero(t, code, errout.String())
			require.JSONEq(t, `{"generations":[]}`, out.String())
		} else {
			require.Equal(t, 1, code)
			require.Contains(t, errout.String(), tc.err.Error())
			require.Empty(t, out.String())
		}
	}
}
