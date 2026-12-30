package launcher

import (
	"fmt"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/worktree"
)

func TmpIgnoreWarningBody(repo string, issue int) string {
	return fmt.Sprintf("Warning: `tmp/` is not ignored in %s. Scratch files such as tmp/review-result.json could be committed by a broad git add; add `tmp/` to .gitignore. sushisoup does not change .gitignore.\nhttps://github.com/%s/issues/%d", repo, repo, issue)
}

func TmpIgnoreSlackText(repo string, issue int) string {
	return fmt.Sprintf("sushisoup tmp ignore [warning]\n%s#%d\nhttps://github.com/%s/issues/%d\nrepo: %s\nfix: add tmp/ to .gitignore (sushisoup does not change it)", repo, issue, repo, issue, repo)
}

func (c cycle) warnTmpIgnore(run store.LauncherRun, tree string) {
	if _, present := run.Metadata["tmp_ignore_warning"]; present {
		return
	}
	check := c.checkIgnore
	if check == nil {
		check = func(dir string, args ...string) gh.Result {
			return worktree.RunGitContext(c.commandContext(), c.environment, dir, args...)
		}
	}
	result := check(tree, "check-ignore", "-q", "--no-index", "tmp/review-result.json")
	switch result.Code {
	case 0:
		return
	case 1:
	default:
		c.log("WARN: tmp ignore check failed for %s#%d (git exit %d)", run.Repo, run.Issue, result.Code)
		return
	}
	recorded, err := c.db.RecordTmpIgnoreWarning(c.ctx, run, time.Now())
	if err != nil || !recorded {
		c.log("WARN: tmp ignore warning marker not recorded for %s#%d (%T); skipping notice", run.Repo, run.Issue, err)
		return
	}
	message := fmt.Sprintf("sushisoup tmp ignore [warning]\nrun: %s\nsource: %s\nbase: %s\nstatus: %s\nrepo: %s\nfix: add tmp/ to .gitignore", run.ID, store.TaskIssueURL(run.TaskRepository(), run.Issue), run.Parent, run.Status, run.Repo)
	if run.HasWritableTaskIssue() {
		message = TmpIgnoreSlackText(run.Repo, run.Issue)
		body := TmpIgnoreWarningBody(run.Repo, run.Issue)
		if result := c.gh.Run([]string{"issue", "comment", fmt.Sprint(run.Issue), "--repo", run.Repo, "--body", body}); result.Code != 0 {
			c.log("WARN: tmp ignore warning comment failed for %s#%d", run.Repo, run.Issue)
		}
	}
	if c.lookup != nil {
		if url := strings.TrimSpace(c.lookup("SUSHISOUP_SLACK_WEBHOOK_URL")); url != "" {
			if err := c.post(url, message); err != nil {
				c.log("WARN: tmp ignore warning Slack post failed for %s#%d (%T)", run.Repo, run.Issue, err)
			}
		}
	}
}
