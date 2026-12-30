package pmservice

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

func (w *worker) fileResidualIssues(run *store.PMRun, job *store.PMStep, head string) ([]pmprotocol.ResidualIssueLink, error) {
	input := protocolDocument(job.Input)
	if text(input, "review_status") != "residual" {
		return nil, nil
	}
	findings, err := handoffItems(input, "must_fix")
	if err != nil || len(findings) == 0 {
		return nil, prePR("residual_findings_missing", "final review must supply the residual findings before PR preparation")
	}
	links := make([]pmprotocol.ResidualIssueLink, 0, len(findings))
	for i := range findings {
		finding, err := w.db.PMResidualIssue(run, job, i, "", "")
		if err != nil {
			return nil, err
		}
		if finding == nil {
			return nil, prePR("residual_finding_missing", "residual finding does not match the authoritative final review")
		}
		if finding.Number == 0 {
			finding, err = w.createResidualIssue(run, job, head, i, finding)
			if err != nil {
				return nil, err
			}
		}
		links = append(links, pmprotocol.ResidualIssueLink{Number: finding.Number, Title: finding.Title})
	}
	return links, nil
}

func (w *worker) createResidualIssue(run *store.PMRun, job *store.PMStep, head string, index int, finding *store.ResidualIssue) (*store.ResidualIssue, error) {
	attribution := fmt.Sprintf("Parent issue #%d", run.Issue)
	if !run.HasWritableTaskIssue() {
		attribution = "Task " + run.TaskName()
	}
	body := fmt.Sprintf("%s\nReviewed head_sha: `%s`\n\nTitle: %s\nLocation: %s\nSeverity: %s\n\nDescription:\n%s\n\nEvidence:\n%s\n\nContract:\n%s\n\nFiled automatically from residual final-review finding after sushisoup base-rewrite + fix bound. Triage or resolve before release; not queued automatically (`status:ready` omitted).",
		attribution, head, finding.Title, finding.Location, finding.Severity, finding.Description, finding.Evidence, finding.Contract)
	notAttempted := func(code reviewprotocol.Code, reason string) (*store.ResidualIssue, error) {
		if _, err := w.db.PMResidualIssue(run, job, index, store.RunEventResidualNotAttempted, ""); err != nil {
			return nil, err
		}
		return nil, prePR(code, reason)
	}
	if !run.HasWritableTaskIssue() {
		if err := basesync.ValidateExternalTaskText(run.SourceRepository, run.Repository, run.Issue, finding.Title, body); err != nil {
			return notAttempted("external_residual_text_refused", err.Error())
		}
		enabled, err := w.workIssuesEnabled(run.Repository)
		if err != nil {
			return notAttempted("work_repository_issues_unverified", err.Error())
		}
		if !enabled {
			return notAttempted("work_repository_issues_disabled", "required residual issue cannot be filed because issues are disabled in the work repository")
		}
	}
	ctx, cancel := context.WithTimeout(w.d.cliContext(), duration(w.d.PRWriterTimeout, 60*time.Second))
	defer cancel()
	cmd := runtimeenv.Command(ctx, w.d.Environment, "gh", "issue", "create", "--repo", gh.ResidualHost+"/"+run.Repository,
		"--label", "release-blocker", "--title", finding.Title, "--body", body)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		return notAttempted("residual_issue_not_attempted", "could not start gh issue create; check the GitHub CLI installation")
	}
	if err := cmd.Wait(); err != nil || ctx.Err() != nil {
		if cleanup := w.stopWriter(cmd.Process.Pid); cleanup != nil {
			return nil, cleanup
		}
		return nil, uncertainPR("residual_issue_create_uncertain")
	}
	address := strings.TrimSpace(out.String())
	if _, err := store.ResidualIssueNumber(run.Repository, address); err != nil {
		return nil, uncertainPR("residual_issue_identity_unverified")
	}
	filed, err := w.db.PMResidualIssue(run, job, index, store.RunEventResidualFiled, address)
	if err != nil || filed == nil {
		return nil, uncertainPR("residual_issue_completion_unverified")
	}
	return filed, nil
}
