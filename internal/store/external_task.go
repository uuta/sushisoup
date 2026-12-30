package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// HasWritableTaskIssue is the single policy for addressing the task issue.
func HasWritableTaskIssue(sourceRepository string) bool { return sourceRepository == "" }

func (r Run) HasWritableTaskIssue() bool { return HasWritableTaskIssue(r.SourceRepository) }

func (r Run) TaskRepository() string {
	if r.HasWritableTaskIssue() {
		return r.Repo
	}
	return r.SourceRepository
}

func TaskIssueURL(repo string, issue int) string {
	return fmt.Sprintf("https://github.com/%s/issues/%d", repo, issue)
}

type ApprovedTask struct {
	Title        string  `json:"title"`
	Body         string  `json:"body"`
	OriginalBody *string `json:"original_body,omitempty"`
	Code         string  `json:"code"`
}

func (a ApprovedTask) ApprovalCode(source, work string, issue int, base string) string {
	original := a.Body
	if a.OriginalBody != nil {
		original = *a.OriginalBody
	}
	raw, _ := json.Marshal([]any{strings.ToLower(source), issue, a.Title, original, a.Body, a.OriginalBody != nil, strings.ToLower(work), base})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (a ApprovedTask) valid(r LauncherRun) bool {
	return a.Title != "" && a.Code == a.ApprovalCode(r.SourceRepository, r.Repo, r.Issue, r.Parent)
}

func (r LauncherRun) ApprovedSnapshot() (IssueSnapshot, error) {
	if r.Approval == nil || !r.Approval.valid(r) {
		return IssueSnapshot{}, errors.New("external run has no valid approval record")
	}
	return r.Approval.snapshot(), nil
}

func (a ApprovedTask) snapshot() IssueSnapshot {
	return IssueSnapshot{Title: a.Title, Body: a.Body, State: "OPEN"}
}

func (r *LauncherRun) readApproval(ctx context.Context, db reviewDB) error {
	if err := db.QueryRow(ctx, `SELECT (`+approvalSQL+`) FROM agent_runs WHERE run_id=$1`, r.ID).Scan(&r.Approval); err != nil {
		return err
	}
	_, err := r.ApprovedSnapshot()
	return err
}

func (r WatcherRun) ApprovedSnapshot() (IssueSnapshot, error) {
	return LauncherRun{Run: Run{Repo: r.Repository, SourceRepository: r.SourceRepository, Issue: r.Issue},
		Parent: r.ParentBranch, Approval: r.Approval}.ApprovedSnapshot()
}
