package pmservice

import (
	"errors"
	"fmt"
	"github.com/uuta/sushisoup/internal/store"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func prRow(head, branch string) string {
	return `{"number":7,"head":{"repo":{"full_name":"o/r"},"user":{"login":"o"},"ref":"` + branch + `","sha":"` + head + `"},"base":{"ref":"main","repo":{"full_name":"o/r"}}}`
}
func TestPMPR(t *testing.T) {
	for _, name := range []string{"create", "alternate-base", "existing", "ambiguous", "mismatch", "discovery-nonzero", "discovery-malformed", "discovery-object-empty", "discovery-object-keys", "discovery-null-repo", "remote-nonzero", "remote-changed", "local-head-missing", "local-head-changed", "wrong-remote", "two-push-urls", "remote-default", "configured-default", "parent-branch", "branch-dash", "branch-plus", "detached", "moved-head", "push-bad-stderr", "create-nonzero", "create-timeout", "create-missing", "create-bad-stdout", "create-unverified", "percent-branch", "existing-bool-number", "existing-string-number", "ls-remote-nonzero", "ls-remote-malformed", "ls-remote-empty", "push-timeout", "local-dirty", "discovery-short-circuit", "discovery-bad-stderr", "remote-bad-stderr", "writer-record-refused", "after-create-mismatch", "residual", "residual-replay", "residual-external", "residual-external-replay", "residual-hidden", "residual-fence", "residual-preview-error", "residual-remote-moved", "residual-nonzero", "residual-timeout", "residual-bad-url", "residual-missing"} {
		t.Run("pm-pr-"+name, func(t *testing.T) {
			external := strings.HasPrefix(name, "residual-external")
			replay := strings.HasSuffix(name, "-replay")
			git, err := exec.LookPath("git")
			require.NoError(t, err)
			binary, err := os.Executable()
			require.NoError(t, err)
			root := isolate(t)
			wt, bare := filepath.Join(root, ".worktrees/1"), filepath.Join(root, "origin.git")
			require.NoError(t, os.MkdirAll(wt, 0700))
			env := []string{"HOME=" + root, "PATH=/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_NAME=Unit", "GIT_AUTHOR_EMAIL=unit@example.invalid", "GIT_COMMITTER_NAME=Unit", "GIT_COMMITTER_EMAIL=unit@example.invalid"}
			setupGit := func(dir string, args ...string) string { return prGit(t, git, env, dir, args...) }
			setupGit(root, "init", "--bare", "--quiet", "--initial-branch=main", bare)
			setupGit(wt, "init", "--quiet", "--initial-branch=main")
			require.NoError(t, os.WriteFile(filepath.Join(wt, "content"), []byte("fixture\n"), 0600))
			setupGit(wt, "add", "content")
			setupGit(wt, "commit", "--quiet", "-m", "fixture")
			setupGit(wt, "remote", "add", "origin", bare)
			setupGit(wt, "push", "--quiet", "origin", "main")
			setupGit(wt, "remote", "set-url", "--push", "origin", "https://github.com/o/r.git")
			setupGit(wt, "checkout", "--quiet", "-b", "feat/1")
			head := setupGit(wt, "rev-parse", "HEAD")
			branch := "feat/1"
			if name == "percent-branch" {
				branch = "feat/é#1"
				setupGit(wt, "branch", "-m", branch)
			}
			if name == "branch-dash" {
				branch = "-feature"
			}
			if name == "branch-plus" {
				branch = "+feature"
			}
			cfg := config.Repository{FullName: "o/r", Enabled: true, WorkspaceRoot: root, DefaultBranch: "main"}
			run := passRun()
			run.Set("status", "reviewing")
			run.Set("branch_name", branch)
			base := "main"
			if name == "alternate-base" {
				base = "release"
				setupGit(wt, "push", "--quiet", bare, "HEAD:refs/heads/release")
				setupGit(wt, "config", "remote.origin.fetch", "+refs/heads/release:refs/remotes/origin/release")
				setupGit(wt, "update-ref", "-d", "refs/remotes/origin/main")
			}
			run.Set("parent_branch", base)
			job := passJob("pr_preparation", "pending")
			job.Set("source_review_execution_id", passID)
			job.Set("input", pyjson.O("head_sha", head))
			body := "Verified fixture body\n\nCloses #1"
			issueNumber, attribution, writerHead := 44, "Parent issue #1", "o:"+branch
			if external {
				run.Set("source_repository", "upstream/tool")
				issueNumber, attribution, writerHead = 1, "Task run: "+fixtureRunID(1), branch
				body = "Verified fixture body"
			}
			issueRef := fmt.Sprintf("#%d", issueNumber)
			address := fmt.Sprintf("https://github.com/o/r/issues/%d", issueNumber)
			if name == "residual-fence" {
				body += "\n\n" + "```go\nexample()"
			}
			result := pyjson.O("action", "open_pr", "title", "Fixture PR 日本語", "body", body)
			if name == "residual" {
				const before = "![Before](https://example.test/before.png?key=desktop)"
				const after = "![After](https://example.test/after.png?key=mobile)"
				const criterion = "Confirm the rollout in production."
				input := object(job.Get("input"))
				input.Set("submission_evidence", pyjson.O("commands", []any{"CHECK_TOKEN=fixture-pr-token go test ./...", "curl --user bob:fixture-pr-password https://x.dev/a"}, "outcomes", []any{"passed", "exit 0"},
					"before", before, "after", after))
				input.Set("unverifiable_external", []any{criterion})
				result.Set("summary", "Ready for maintainer review")
				result.Set("instructions", nil)
				result.Set("human_attention_reason", nil)
				body = "Before, logs obscured the result. Now maintainers see the outcome first.\n\n" +
					"| Before | After |\n| --- | --- |\n| " + before + " | " + after + " |\n\n" +
					"<details>\n<summary>Verification evidence</summary>\n\n- `CHECK_TOKEN=[REDACTED] go test ./...` — passed\n" +
					"- `curl --user bob:[REDACTED] https://x.dev/a` — exit 0\n\n</details>"
				result.Set("body", body)
				result, err = pmprotocol.Validate("pr_preparation", result, input)
				require.NoError(t, err)
				body = strings.Replace(body, "- `CHECK_TOKEN=[REDACTED] go test ./...` — passed",
					"```\nCommand: CHECK_TOKEN=[REDACTED] go test ./...\nOutcome: passed\n```", 1)
				body = strings.Replace(body, "\n- `curl --user bob:[REDACTED] https://x.dev/a` — exit 0",
					"\n\n```\nCommand: curl --user bob:[REDACTED] https://x.dev/a\nOutcome: exit 0\n```", 1)
				body += "\n\nSupervisor/human verifies these items before merge.\n- " + criterion
				require.Equal(t, body, text(result, "body"))
			}
			job.Set("result", result)
			if external {
				body += "\n\n" + attribution
			} else {
				body = strings.Replace(body, "Closes #1", "Refs #1", 1)
			}
			command := prCommandConfig{Root: root, Git: git, Bare: bare, Mode: name}
			shellQuote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
			script := "#!/bin/sh\nexec " + shellQuote(binary) + " -test.run=^TestPRCommandChild$ -- git \"$@\"\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "git"), []byte(script), 0700))
			// A shell writer records argv without starting the whole Go test binary;
			// child admission remains fast when other packages compile concurrently.
			residual := strings.HasPrefix(name, "residual")
			issueScript := ""
			writerRepo := "o/r"
			var hostArgs []string
			if residual {
				hostArgs = []string{"--hostname", "github.com"}
				writerRepo = "github.com/o/r"
				object(job.Get("input")).Set("review_status", "residual")
				object(job.Get("input")).Set("must_fix", []any{pyjson.O("title", "Residual defect")})
				issueScript = "if [ \"$1\" = issue ]; then\nprintf '%s\\0' \"$@\" > " + shellQuote(filepath.Join(root, "issue-args")) + "\n"
				switch name {
				case "residual-nonzero":
					issueScript += "exit 1\n"
				case "residual-timeout":
					issueScript += "exec /bin/sleep 3600\n"
				case "residual-bad-url":
					issueScript += "printf 'https://github.com/other/r/issues/44\\n'\nexit 0\n"
				default:
					issueScript += "printf '%s\\n' " + shellQuote(address) + "\nexit 0\n"
				}
				issueScript += "fi\n"
			}
			writerScript := "#!/bin/sh\n" + issueScript + "printf '%s\\0' \"$@\" > " + shellQuote(filepath.Join(root, "writer-args")) + "\nprintf ready > " + shellQuote(filepath.Join(root, "writer-ready")) + "\n"
			switch name {
			case "create-timeout", "writer-record-refused":
				writerScript += "exec /bin/sleep 3600\n"
			case "create-bad-stdout":
				writerScript += "printf '\\377'\n"
			case "create-nonzero":
				writerScript += "exit 1\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "gh"), []byte(writerScript), 0700))
			// Keep executable lookup inside the fixture, even when gh is removed.
			childEnv := append(env, "PATH="+root, "SUSHISOUP_PR_COMMAND_CHILD=1", "SUSHISOUP_PR_COMMAND_CONFIG="+filepath.Join(root, "command.json"))
			if replay {
				// The alternate host can return identical repository names, refs and SHAs.
				// Explicit host arguments must bind every residual request anyway.
				t.Setenv("GH_HOST", "alternate.example.test")
				childEnv = append(childEnv, "GH_HOST=alternate.example.test")
			}
			t.Setenv("PATH", t.TempDir())
			db, g := NewMockStore(t), NewMockGitHub(t)
			now := time.Now()
			w := worker{db: db, errout: io.Discard, d: Dependencies{Git: filepath.Join(root, "git"), Environment: childEnv, GH: g, Now: func() time.Time { return now }, PRWriterTimeout: 100 * time.Millisecond, TermGrace: 100 * time.Millisecond, KillGrace: 100 * time.Millisecond}}
			// Expected argv and refusal codes replace app.finite_orchestration.github_prepare_pr / _matching_pr
			// and app.base_sync.push_feature_branch. Preserve operand order and fences.
			gitArgs := [][]string{
				{"diff", "--no-ext-diff", "--quiet", "HEAD", "--"}, {"rev-parse", "--verify", "HEAD"},
				{"remote", "get-url", "--push", "--all", "origin"}, {"check-ref-format", "refs/heads/" + branch},
				{"check-ref-format", "refs/heads/main"}, {"ls-remote", "--symref", "--", "origin", "HEAD"},
				{"check-ref-format", "refs/heads/main"}, {"rev-parse", "--abbrev-ref", "HEAD"},
				{"rev-parse", "HEAD"}, {"push", "https://github.com/o/r.git", "--", head + ":refs/heads/" + branch},
				{"diff", "--no-ext-diff", "--quiet", "HEAD", "--"}, {"rev-parse", "--verify", "HEAD"},
			}
			discovery := gh.Result{Out: "[]"}
			remote := gh.Result{Out: head + "\n"}
			verified := gh.Result{Out: "[" + strings.Replace(prRow(head, branch), `"base":{"ref":"main"`, `"base":{"ref":"`+base+`"`, 1) + "]"}
			code := ""
			uncertain := false
			gitCount := len(gitArgs)
			ghCount := 3
			writer := true
			completeWriter := true
			number := 7
			refuse := func(c string, n int) { code = c; gitCount = n; writer = false; ghCount = 1; completeWriter = false }
			pushFailure := func(n int) { refuse("pr_branch_publication_failed", n) }
			switch name {
			case "local-head-missing":
				object(job.Get("input")).Set("head_sha", nil)
				refuse("pr_reviewed_head_missing", 0)
				ghCount = 0
			case "local-head-changed":
				object(job.Get("input")).Set("head_sha", strings.Repeat("a", 40))
				refuse("pr_local_head_changed", 2)
				ghCount = 0
			case "local-dirty":
				require.NoError(t, os.WriteFile(filepath.Join(wt, "content"), []byte("changed\n"), 0600))
				refuse("pr_local_head_verification_failed", 1)
				ghCount = 0
			case "existing", "existing-bool-number", "existing-string-number":
				discovery = verified
				writer = false
				completeWriter = false
				ghCount = 2
				gitArgs = append(gitArgs[:2], gitArgs[10:]...)
				gitCount = 4
				if name == "existing-bool-number" {
					discovery.Out = strings.Replace(discovery.Out, `"number":7`, `"number":true`, 1)
					number = 1
				}
				if name == "existing-string-number" {
					discovery.Out = strings.Replace(discovery.Out, `"number":7`, `"number":" 7 "`, 1)
				}
			case "ambiguous":
				discovery.Out = "[" + prRow(head, branch) + "," + prRow(head, branch) + "]"
				refuse("pr_identity_ambiguous", 2)
			case "mismatch":
				discovery.Out = "[" + prRow(strings.Repeat("a", 40), branch) + "]"
				refuse("pr_coordinates_mismatch", 2)
			case "discovery-nonzero":
				discovery.Code = 1
				refuse("pr_discovery_failed", 2)
			case "discovery-malformed", "discovery-object-keys", "discovery-null-repo":
				discovery.Out = map[string]string{"discovery-malformed": "{", "discovery-object-keys": `{"x":1}`, "discovery-null-repo": `[{"head":{"repo":null}}]`}[name]
				refuse("pr_discovery_failed", 2)
			case "discovery-object-empty":
				discovery.Out = `{}`
			case "discovery-short-circuit":
				discovery.Out = `[{"head":{"repo":{"full_name":"other/repo"},"user":null}}]`
			case "discovery-bad-stderr":
				discovery.Err = string([]byte{255})
				refuse("pr_discovery_failed", 2)
			case "remote-nonzero", "remote-changed", "remote-bad-stderr":
				refuse(map[string]string{"remote-nonzero": "pr_remote_head_unavailable", "remote-changed": "pr_remote_head_changed", "remote-bad-stderr": "pr_remote_head_verification_failed"}[name], 10)
				ghCount = 2
				if name == "remote-nonzero" {
					remote.Code = 1
				}
				if name == "remote-changed" {
					remote.Out = strings.Repeat("a", 40)
				}
				if name == "remote-bad-stderr" {
					remote.Err = string([]byte{255})
				}
			case "wrong-remote":
				setupGit(wt, "remote", "set-url", "--push", "origin", "https://github.com/other/repo.git")
				pushFailure(3)
			case "two-push-urls":
				setupGit(wt, "remote", "set-url", "--add", "--push", "origin", "https://github.com/other/repo.git")
				pushFailure(3)
			case "configured-default":
				cfg.DefaultBranch = branch
				pushFailure(4)
			case "remote-default":
				setupGit(bare, "update-ref", "refs/heads/feat/1", head)
				setupGit(bare, "symbolic-ref", "HEAD", "refs/heads/feat/1")
				gitArgs[6][1] = "refs/heads/feat/1"
				pushFailure(7)
			case "parent-branch":
				run.Set("parent_branch", branch)
				pushFailure(8)
			case "branch-dash", "branch-plus":
				pushFailure(3)
			case "detached":
				setupGit(wt, "checkout", "--quiet", "--detach")
				pushFailure(8)
			case "moved-head":
				setupGit(wt, "commit", "--allow-empty", "--quiet", "-m", "future")
				command.Future = setupGit(wt, "rev-parse", "HEAD")
				setupGit(wt, "update-ref", "refs/heads/feat/1", head)
				pushFailure(9)
			case "ls-remote-empty":
				setupGit(bare, "symbolic-ref", "HEAD", "refs/heads/missing")
				pushFailure(6)
			case "ls-remote-nonzero", "ls-remote-malformed":
				command.Override = append([]string{"-C", wt}, gitArgs[5]...)
				if name == "ls-remote-nonzero" {
					command.Exit = 3
				} else {
					command.Out = []byte("ref: refs/heads/main HEAD\n")
				}
				pushFailure(6)
			case "push-bad-stderr", "push-timeout":
				pushFailure(10)
				if name == "push-timeout" {
					w.d.PushTimeout = 500 * time.Millisecond
				}
			case "create-missing":
				require.NoError(t, os.Remove(filepath.Join(root, "gh")))
				code = "pr_writer_not_started"
				writer = false
				completeWriter = false
				ghCount = 2
			case "create-nonzero", "create-timeout", "create-bad-stdout", "writer-record-refused":
				code = map[string]string{"create-nonzero": "pr_create_failed", "create-timeout": "pr_create_deadline_exceeded", "create-bad-stdout": "pr_writer_completion_unverified", "writer-record-refused": "pr_writer_completion_unverified"}[name]
				uncertain = true
				ghCount = 2
				completeWriter = name == "create-nonzero"
			case "create-unverified":
				verified.Out = "[]"
				code = "pr_created_identity_unverified"
				uncertain = true
			case "after-create-mismatch":
				verified.Out = "[" + prRow(strings.Repeat("a", 40), branch) + "]"
				code = "pr_coordinates_mismatch"
				uncertain = true
			}
			var renderedPR, preview *gh.Result
			var filedCall *mock.Call
			if residual {
				section := "Residual review findings filed for pre-release triage:\n- " + issueRef + ": Residual defect"
				body += "\n\n" + section
				success := name == "residual" || replay || external
				if external {
					verified.Out = "[" + strings.Replace(prRow(head, branch), `{"number":7,`,
						`{"number":7,"body":`+strconv.Quote(body)+",", 1) + "]"
				}
				rendered := `<ul><li><a href="` + address + `">` + issueRef + `</a>: Residual defect</li></ul>`
				if name == "residual" {
					rendered = `<p>Before, logs obscured the result. Now maintainers see the outcome first.</p>
<table><tr><td><img src="https://example.test/before.png?key=desktop"></td><td><img src="https://example.test/after.png?key=mobile"></td></tr></table>
<details><summary>Verification evidence</summary><pre><code>Command: CHECK_TOKEN=[REDACTED] go test ./...
Outcome: passed
</code></pre></details>
<p>Supervisor/human verifies these items before merge.</p><ul><li>Confirm the rollout in production.</li></ul>
<p>Residual review findings filed for pre-release triage:</p><ul><li><a href="https://github.com/o/r/issues/44">#44</a>: Residual defect</li></ul>`
				}
				if success || name == "residual-hidden" || name == "residual-remote-moved" {
					preview = &gh.Result{Out: rendered}
				}
				if name == "residual-fence" || name == "residual-preview-error" {
					preview = &gh.Result{Out: "<pre><code>example()\n\n" + section + "</code></pre>"}
					writer, completeWriter, ghCount = false, false, 2
					if name == "residual-preview-error" {
						preview = &gh.Result{Code: 1, Err: "temporary renderer outage"}
					}
					code = store.ResidualPreviewUnverified
				} else if name == "residual-remote-moved" {
					gitArgs = append(gitArgs, gitArgs[10:]...)
					gitCount = len(gitArgs)
					writer, completeWriter, ghCount = false, false, 2
					code = "pr_remote_head_changed"
				} else if success || name == "residual-hidden" {
					headCheck := gitArgs[10:12]
					gitArgs = append(gitArgs, headCheck...)
					gitArgs = append(gitArgs, headCheck...)
					reservePR := db.EXPECT().PMRecordResidualPR(mock.Anything, mock.Anything, 0, "").Return(nil).Once()
					if success {
						gitArgs = append(gitArgs, headCheck...)
						db.EXPECT().PMRecordResidualPR(mock.Anything, mock.Anything, 7, section).Return(nil).Once().NotBefore(reservePR)
					} else {
						rendered = "<p>Closing #1</p><!--" + section + "-->"
						code, uncertain = "residual_pr_revalidation_failed", true
					}
					gitCount = len(gitArgs)
					renderedPR = &gh.Result{Out: strings.Replace(prRow(head, branch), `{"number":7,`,
						"{\"number\":7,\"state\":\"open\",\"body_html\":"+strconv.Quote(rendered)+",", 1)}
				} else {
					writer, completeWriter, ghCount = false, false, 2
					code = map[string]string{"residual-nonzero": "residual_issue_create_uncertain", "residual-timeout": "residual_issue_create_uncertain",
						"residual-bad-url": "residual_issue_identity_unverified", "residual-missing": "residual_issue_not_attempted"}[name]
					uncertain = name != "residual-missing"
					if !uncertain {
						require.NoError(t, os.Remove(filepath.Join(root, "gh")))
					}
				}
				finding := &store.ResidualIssue{Title: "Residual defect", Location: "file.go:3", Severity: "high",
					Description: "concrete defect", Evidence: "observed failure", Contract: "required behavior"}
				filed := *finding
				filed.Number, filed.URL = issueNumber, address
				reservation := finding
				if replay {
					reservation = &filed
				}
				reserve := db.EXPECT().PMResidualIssue(mock.Anything, mock.Anything, 0, "", "").Return(reservation, nil).Once()
				if preview != nil && !replay {
					filedCall = db.EXPECT().PMResidualIssue(mock.Anything, mock.Anything, 0, store.RunEventResidualFiled, address).Return(&filed, nil).Once().NotBefore(reserve)
				}
				if name == "residual-missing" {
					db.EXPECT().PMResidualIssue(mock.Anything, mock.Anything, 0, store.RunEventResidualNotAttempted, "").Return(finding, nil).Once().NotBefore(reserve)
				}
			}
			prWriteConfig(t, command)
			discoverArgs := append([]string{"api", "-X", "GET", "repos/o/r/pulls", "-f", "state=open", "-f", "head=o:" + branch, "-f", "per_page=100"}, hostArgs...)
			remoteBranch := "feat%2F1"
			if name == "percent-branch" {
				remoteBranch = "feat%2F%C3%A9%231"
			}
			remoteArgs := append([]string{"api", "repos/o/r/commits/" + remoteBranch, "--jq", ".sha"}, hostArgs...)
			var previousGH *mock.Call
			if ghCount > 0 {
				previousGH = g.EXPECT().Run(discoverArgs).Return(discovery).Once()
			}
			if ghCount > 1 {
				previousGH = g.EXPECT().Run(remoteArgs).Run(func([]string) {
					if name == "create-missing" {
						_, err := os.Stat(filepath.Join(root, "gh"))
						require.True(t, os.IsNotExist(err))
					}
				}).Return(remote).Once().NotBefore(previousGH)
			}
			if external {
				previousGH = g.EXPECT().Run([]string{"api", "repos/o/r", "--hostname", "github.com", "--jq", ".has_issues"}).
					Return(gh.Result{Out: "true"}).Once().NotBefore(previousGH)
			}
			if preview != nil {
				render := g.EXPECT().Run([]string{"api", "markdown", "--hostname", "github.com", "--method", "POST", "-H", "Accept: text/html",
					"-f", "mode=gfm", "-f", "context=o/r", "-f", "text=" + body}).Run(func([]string) {
					_, err := os.Stat(filepath.Join(root, "writer-args"))
					require.ErrorIs(t, err, os.ErrNotExist, "preview must precede the PR writer")
				}).Return(*preview).Once().NotBefore(previousGH)
				if filedCall != nil {
					render.NotBefore(filedCall)
				}
				previousGH = render
			}
			if preview != nil && code != store.ResidualPreviewUnverified {
				after := remote
				if name == "residual-remote-moved" {
					after.Out = strings.Repeat("f", 40)
				}
				previousGH = g.EXPECT().Run(remoteArgs).Return(after).Once().NotBefore(previousGH)
			}
			if ghCount > 2 {
				previousGH = g.EXPECT().Run(discoverArgs).Return(verified).Once().NotBefore(previousGH)
			}
			if renderedPR != nil {
				g.EXPECT().Run([]string{"api", "repos/o/r/pulls/7", "--hostname", "github.com", "-H", "Accept: application/vnd.github.html+json"}).Return(*renderedPR).Once().NotBefore(previousGH)
			}
			var pid int
			if writer {
				var recordErr error
				if name == "writer-record-refused" {
					recordErr = errors.New("receipt refused")
				}
				db.EXPECT().PMRecordEffectProcess(passID, mock.Anything, mock.Anything, now.Add(w.d.PRWriterTimeout)).Run(func(_ string, p, group int, _ time.Time) {
					require.Positive(t, p)
					require.Equal(t, p, group)
					pid = p
					t.Cleanup(func() {
						if t.Failed() {
							_ = syscall.Kill(-p, syscall.SIGKILL)
						}
					})
					// Wait only for child admission, so refusal deterministically tests a live writer.
					require.Eventually(t, func() bool {
						info, err := os.Stat(filepath.Join(root, "writer-ready"))
						return err == nil && info.Size() > 0
					}, 5*time.Second, time.Millisecond)
				}).Return(recordErr).Once()
				if completeWriter {
					db.EXPECT().PMCompleteEffectProcess(passID).Return(nil).Once()
				}
			}
			db.EXPECT().PMExpire().Return(nil).Once()
			db.EXPECT().PMRuns().Return(fixtureRows[store.PMRun](t, []*pyjson.Object{run}), nil).Once()
			db.EXPECT().ReadPMRun(fixtureRunID(1)).Return(fixtureRow[store.PMRun](t, run), nil).Times(2)
			db.EXPECT().CommandCurrentResult(fixtureRunID(1)).Return(nil, nil).Once()
			db.EXPECT().PMFailures(fixtureRunID(1)).Return(nil, nil).Once()
			if replay {
				job.Set("effect_state", "applying")
				db.EXPECT().PMRecoverResidualPR(mock.Anything, mock.Anything).Return(nil, nil).Once()
			} else {
				db.EXPECT().PMBeginEffect(passID).Return(fixtureRow[store.PMStep](t, job), nil).Once()
			}
			db.EXPECT().PMEffects(fixtureRunID(1)).Return(fixtureRows[store.PMStep](t, []*pyjson.Object{job}), nil).Once()
			if code == "" {
				db.EXPECT().PMFinishPR(passID, number).Return(nil).Once()
				var reserved *pyjson.Object
				if name == "create" {
					// A failed observation write after PR creation still finishes the pass.
					reserved = pyjson.O("submission_id", "s", "observation", pyjson.O("summary", "Merge parsers", "location", "a.go", "concern", "copies", "benefit", "one owner"))
					g.EXPECT().Run(mock.MatchedBy(func(args []string) bool { return len(args) > 1 && args[0] == "issue" && args[1] == "create" })).Return(gh.Result{Code: 1, Err: "label not found"}).Once()
				}
				db.EXPECT().ReserveObservation(fixtureRunID(1), text(object(run.Get("metadata")), "orchestration_generation")).Return(fixtureRow[store.ReservedObservation](t, reserved), nil).Once()
				db.EXPECT().PMClaim("").Return(nil, nil).Once()
			} else {
				persisted := code
				if uncertain {
					persisted = "effect_" + code
				}
				db.EXPECT().PMBlock(passID, mock.MatchedBy(func(reason string) bool {
					if uncertain {
						return strings.Contains(reason, "inspect external reality before retrying")
					}
					return strings.HasPrefix(reason, "PR creation was not attempted ("+code+"):")
				}), persisted, uncertain, (*store.DeliveryReceipt)(nil)).Return(true, nil).Once()
			}
			started := time.Now()
			_, err = w.pass([]config.Repository{cfg})
			require.NoError(t, err)
			require.Less(t, time.Since(started), 10*time.Second, "short timers must not wait for production deadlines")
			var expected [][]string
			scan := [][]string{
				{"check-ref-format", "refs/heads/" + base},
				{"rev-parse", "--verify", "--quiet", "refs/remotes/origin/" + base + "^{commit}"},
				{"fetch", "origin", "--", "refs/heads/" + base},
				{"rev-parse", "--verify", "--quiet", "FETCH_HEAD^{commit}"},
				{"log", "--format=%B%x00", head, "^" + head, "--"},
			}
			for index, args := range gitArgs[:gitCount] {
				if len(args) > 0 && (args[0] == "push" && len(args) > 2 || index == 2 && strings.HasPrefix(name, "existing")) {
					for _, check := range scan {
						expected = append(expected, append([]string{"git", "-C", wt}, check...))
					}
				}
				expected = append(expected, append([]string{"git", "-C", wt}, args...))
			}
			require.Equal(t, expected, prCalls(t, root))
			writerArgs, readErr := os.ReadFile(filepath.Join(root, "writer-args"))
			if writer {
				require.NoError(t, readErr)
				require.Equal(t, []string{"pr", "create", "--repo", writerRepo, "--base", base, "--head", writerHead, "--title", "Fixture PR 日本語", "--body", body}, strings.Split(strings.TrimSuffix(string(writerArgs), "\x00"), "\x00"))
			} else {
				require.True(t, os.IsNotExist(readErr), "unexpected PR writer")
			}
			if residual {
				raw, err := os.ReadFile(filepath.Join(root, "issue-args"))
				if replay || name == "residual-missing" {
					require.ErrorIs(t, err, os.ErrNotExist)
				} else {
					require.NoError(t, err)
					args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
					require.Equal(t, []string{"issue", "create", "--repo", writerRepo, "--label", "release-blocker", "--title", "Residual defect", "--body"}, args[:9])
					for _, phrase := range []string{attribution, head, "Residual defect", "file.go:3", "high", "concrete defect",
						"observed failure", "required behavior", "base-rewrite + fix bound", "`status:ready` omitted"} {
						require.Contains(t, args[9], phrase)
					}
				}
			}
			if pid > 0 {
				require.Eventually(t, func() bool { return errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) }, time.Second, time.Millisecond, "writer process group leaked: %d", pid)
			}
			if gitCount >= 10 && name != "push-timeout" && name != "push-bad-stderr" && name != "existing" && !strings.HasPrefix(name, "existing-") {
				require.Equal(t, head, setupGit(bare, "rev-parse", "refs/heads/"+branch))
			}
		})
	}
}

func TestWorkerRevalidatesResidualPRProof(t *testing.T) {
	for _, scenario := range []string{"current", "closed", "remote-head-moved", "links-removed", "links-commented-out", "invisible-link-label", "foreign-head", "base-changed", "local-head-moved"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			git := filepath.Join(root, "git")
			head := strings.Repeat("a", 40)
			localHead := head
			if scenario == "local-head-moved" {
				localHead = strings.Repeat("b", 40)
			}
			require.NoError(t, os.WriteFile(git, []byte("#!/bin/sh\ncase \"$3\" in\ndiff) exit 0;;\nrev-parse) echo "+localHead+";;\nesac\n"), 0700))
			db, github := NewMockStore(t), NewMockGitHub(t)
			cfg := config.Repository{WorkspaceRoot: root}
			run := fixtureRow[store.PMRun](t, passRun())
			job := fixtureRow[store.PMStep](t, passJob("pr_preparation", "applying"))
			job.SourceReviewID = passID
			job.Input = fixtureJSON(t, pyjson.O("review_status", "residual"))
			job.Result = fixtureJSON(t, pyjson.O("action", "open_pr"))
			proof := &gh.ResidualPR{Repository: "o/r", Number: 7, HeadSHA: head, HeadBranch: "feat/1", BaseBranch: "main",
				Section: pmprotocol.ResidualIssueSection([]pmprotocol.ResidualIssueLink{{Number: 44, Title: "Remaining defect"}})}
			db.EXPECT().PMRecoverResidualPR(run, job).Return(proof, nil).Once()
			if scenario != "local-head-moved" {
				body, state, remoteHead, headRepo, base := proof.Section, "open", head, "o/r", "main"
				rendered := `<a href="/o/r/issues/44">#44</a>`
				switch scenario {
				case "closed":
					state = "closed"
				case "remote-head-moved":
					remoteHead = strings.Repeat("b", 40)
				case "links-removed":
					body, rendered = "Closing #1", "<p>Closing #1</p>"
				case "links-commented-out":
					body, rendered = "<!--\n"+proof.Section+"\n-->", "<!--"+rendered+"-->"
				case "invisible-link-label":
					rendered = `<a href="/o/r/issues/44">&#x200B;</a>`
				case "foreign-head":
					headRepo = "fork/r"
				case "base-changed":
					base = "other"
				}
				response := fixtureJSON(t, pyjson.O("number", 7, "state", state, "body", body, "body_html", rendered,
					"head", pyjson.O("sha", remoteHead, "ref", "feat/1", "repo", pyjson.O("full_name", headRepo)),
					"base", pyjson.O("ref", base, "repo", pyjson.O("full_name", "o/r"))))
				github.EXPECT().Run([]string{"api", "repos/o/r/pulls/7", "--hostname", "github.com", "-H", "Accept: application/vnd.github.html+json"}).Return(gh.Result{Out: string(response)}).Once()
			}
			if scenario == "current" {
				db.EXPECT().PMFinishPR(job.ID, 7).Return(nil).Once()
				db.EXPECT().ReserveObservation(fixtureRunID(run.Issue), run.Metadata.Generation).Return(nil, nil).Once()
			}
			w := worker{db: db, d: Dependencies{Git: git, GH: github}}
			applied, err := w.apply(cfg, run, job)
			if scenario == "current" {
				require.NoError(t, err)
				require.True(t, applied)
			} else {
				require.Error(t, err)
				require.Equal(t, "residual_pr_revalidation_failed", errorCode(err))
				require.False(t, applied)
			}
		})
	}
}

func TestPMPRMissingIdentity(t *testing.T) {
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID"} {
		t.Run("pm-startup-missing-"+key, func(t *testing.T) {
			root := isolate(t)
			// Store.TestIdentity owns validation; the CLI must return before acquiring a lock.
			d := Dependencies{Paths: func(string) (string, string, error) { return root, root, nil }, Config: func(string) ([]config.Repository, error) { return nil, nil }, Open: func() (Store, error) { return nil, fmt.Errorf("missing %s", key) }}
			require.Equal(t, 1, Run([]string{"--config", "config", "--lock-file", filepath.Join(root, "lock"), "--once"}, root, d, io.Discard, io.Discard))
			_, err := os.Stat(filepath.Join(root, "lock"))
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestExternalPRPublicationGuardsAndRepositoryIdentity(t *testing.T) {
	run := fixtureRow[store.PMRun](t, pyjson.O("repository_full_name", "o/r", "github_issue_number", 1,
		"source_repository", "upstream/tool", "branch_name", "feat/run-example", "parent_branch", "main"))
	g := NewMockGitHub(t)
	w := worker{d: Dependencies{GH: g}}
	head := strings.Repeat("a", 40)
	for _, body := range []string{
		"Reference #1", "[source](/upstream/tool/issues/1)", "[fork](/O/R/issues/1)",
		"[rendered source](https://github.com/upstream/tool/issues/&#49;)",
		`[escaped source](/upstream/tool/issues\/1)`, "Fixes #50",
	} {
		job := &store.PMStep{Input: fixtureJSON(t, pyjson.O("head_sha", head)),
			Result: fixtureJSON(t, pyjson.O("title", "Implement task", "body", body))}
		_, err := w.preparePR(config.Repository{}, run, job)
		require.Equal(t, "external_task_publication_rejected", errorCode(err))
	}
	require.Empty(t, g.Calls)
	matching := strings.NewReplacer("o/r", "O/R", `"login":"o"`, `"login":"O"`).Replace(prRow(head, run.Branch))
	g.EXPECT().Run([]string{"api", "-X", "GET", "repos/o/r/pulls", "-f", "state=open", "-f", "head=o:feat/run-example",
		"-f", "per_page=100", "--hostname", "github.com"}).Return(gh.Result{Out: "[" + matching + "]"}).Once()
	matched, err := w.matchingPR(run, head, "--hostname", "github.com")
	require.NoError(t, err)
	require.Equal(t, 7, matched.number)
}

func TestExternalResidualPRTextUsesVerifiedSection(t *testing.T) {
	run := fixtureRow[store.PMRun](t, pyjson.O("repository_full_name", "o/r", "github_issue_number", 1,
		"source_repository", "upstream/tool"))
	section := pmprotocol.ResidualIssueSection([]pmprotocol.ResidualIssueLink{{Number: 1, Title: "Residual defect"}})
	pr := matchedPR{title: "Implementation", body: "Task run: " + run.RunID + "\n\n" + section}
	require.NoError(t, pr.validateText(run, section))
	require.ErrorContains(t, pr.validateText(run, ""), "references a task issue")
	pr.body = "[source](/upstream/tool/issues/&#49;)\n\n" + section
	require.ErrorContains(t, pr.validateText(run, section), "references a task issue")
	pr.body = "Task run: " + run.RunID + "\n\n" + section + " with altered text"
	require.ErrorContains(t, pr.validateText(run, section), "references a task issue")
}
