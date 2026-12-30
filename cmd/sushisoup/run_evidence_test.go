package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/uuta/sushisoup/internal/store"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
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
	db.EXPECT().ResolveRun(mock.Anything, "", "o/r", 1).Return(store.LauncherRun{ID: "id"}, nil).Once()
	db.EXPECT().RunEvidence(mock.Anything, "id").Return(raw, nil).Once()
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
