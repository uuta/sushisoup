package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/uuta/sushisoup/internal/store"
	"io"
	"strings"
	"time"
)

type evidenceStore interface {
	ResolveRun(context.Context, string, string, int) (store.LauncherRun, error)
	RunEvidence(context.Context, string) (json.RawMessage, error)
	Close()
}

type openEvidenceStore func(context.Context) (evidenceStore, error)

func runEvidence(args []string, out, errout io.Writer, setup func() (openEvidenceStore, bool)) int {
	f := flag.NewFlagSet("run-evidence", flag.ContinueOnError)
	f.SetOutput(errout)
	runID := f.String("run", "", "run UUID")
	repo := f.String("repo", "", "owner/name")
	issue := f.Int("issue", 0, "issue number")
	if err := f.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	parts := strings.Split(*repo, "/")
	validRepo := len(parts) == 2 && parts[0] != "" && parts[1] != "" && !strings.ContainsAny(*repo, " \t\r\n")
	if f.NArg() != 0 || (*runID == "" && (!validRepo || *issue <= 0)) {
		fmt.Fprintln(errout, "run-evidence requires --run or --repo owner/name --issue <positive integer>")
		return 2
	}
	open, ok := setup()
	if !ok {
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := open(ctx)
	if err != nil {
		fmt.Fprintf(errout, "run-evidence: %T\n", err)
		return 1
	}
	defer db.Close()
	selected, err := db.ResolveRun(ctx, *runID, *repo, *issue)
	if err != nil {
		fmt.Fprintf(errout, "run-evidence: %v\n", err)
		return 1
	}
	raw, err := db.RunEvidence(ctx, selected.ID)
	if err == nil {
		err = json.NewEncoder(out).Encode(raw)
	}
	if err != nil {
		fmt.Fprintf(errout, "run-evidence: %T\n", err)
		return 1
	}
	return 0
}
