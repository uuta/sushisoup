package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/uuta/sushisoup/internal/pyuuid"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// ResolveRun resolves an operator selector before any eligibility checks.
func (s *Store) ResolveRun(ctx context.Context, id, repo string, issue int) (LauncherRun, error) {
	invalid := func(message string) (LauncherRun, error) {
		return LauncherRun{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, message)
	}
	if id != "" {
		parsed, err := pyuuid.Parse(id)
		if err != nil {
			return invalid("--run must be a UUID")
		}
		var run LauncherRun
		err = run.scan(s.conn.QueryRow(ctx, "SELECT "+launcherCandidateColumns+" FROM agent_runs WHERE run_id=$1", parsed), &run.CommandQueued, &run.PreviouslyClaimed)
		if err != nil {
			return LauncherRun{}, err
		}
		if (repo != "" && !strings.EqualFold(run.Repo, repo)) || (issue != 0 && run.Issue != issue) {
			return invalid("the supplied run does not belong to the supplied issue")
		}
		return run, nil
	}
	if err := validateCommandCoordinates(repo, issue); err != nil {
		return LauncherRun{}, err
	}
	runs, err := listIssueRuns(ctx, s.conn, repo, issue)
	if err != nil {
		return LauncherRun{}, err
	}
	switch len(runs) {
	case 0:
		return LauncherRun{}, reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found")
	case 1:
		return runs[0], nil
	default:
		return LauncherRun{}, AmbiguousRuns(repo, issue, runs)
	}
}

func AmbiguousRuns(repo string, issue int, runs []LauncherRun) error {
	var message strings.Builder
	fmt.Fprintf(&message, "%s#%d has several runs. Select one with --run <id>:", repo, issue)
	for _, run := range runs {
		fmt.Fprintf(&message, "\n  %s  base=%s  branch=%s  status=%s", run.ID, run.Parent, run.Branch, run.Status)
	}
	return reviewprotocol.NewError(reviewprotocol.ClassValueError, message.String())
}

const issueRunsPredicate = " WHERE repository_full_name=$1 AND github_issue_number=$2"

func (s *Store) ProjectorIssueRuns(ctx context.Context, run Run) ([]Run, error) {
	rows, err := s.conn.Query(ctx, getColumns+issueRunsPredicate, run.Repo, run.Issue)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []Run
	for rows.Next() {
		r, err := scan(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

func listIssueRuns(ctx context.Context, db reviewDB, repo string, issue int) ([]LauncherRun, error) {
	rows, err := db.Query(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2 ORDER BY parent_branch,run_id", repo, issue)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []LauncherRun
	for rows.Next() {
		run, err := scanLauncher(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}
