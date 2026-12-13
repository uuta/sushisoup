package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

type evidenceStore interface {
	RunEvidence(context.Context, string, int) (json.RawMessage, error)
	Close()
}

type openEvidenceStore func(context.Context) (evidenceStore, error)

func runEvidence(args []string, out, errout io.Writer, setup func() (openEvidenceStore, bool)) int {
	f := flag.NewFlagSet("run-evidence", flag.ContinueOnError)
	f.SetOutput(errout)
	repo := f.String("repo", "", "owner/name")
	issue := f.Int("issue", 0, "issue number")
	if err := f.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	parts := strings.Split(*repo, "/")
	if f.NArg() != 0 || len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(*repo, " \t\r\n") || *issue <= 0 {
		fmt.Fprintln(errout, "run-evidence requires --repo owner/name --issue <positive integer>")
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
	raw, err := db.RunEvidence(ctx, *repo, *issue)
	if err == nil {
		err = json.NewEncoder(out).Encode(raw)
	}
	if err != nil {
		fmt.Fprintf(errout, "run-evidence: %T\n", err)
		return 1
	}
	return 0
}
