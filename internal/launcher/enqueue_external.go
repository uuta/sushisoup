package launcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
)

type externalEnqueue struct {
	source, base string
	number       int
	approval     store.ApprovedTask
}

func (c cycle) externalTask(o enqueueOptions, dir string, repo config.Repository) (externalEnqueue, error) {
	owner, name, _ := strings.Cut(o.repo, "/")
	workOwner, workName, _ := strings.Cut(repo.FullName, "/")
	result := c.gh.Run([]string{"api", "graphql", "-f",
		`query=query($owner:String!,$name:String!,$number:Int!,$workOwner:String!,$workName:String!){
          source:repository(owner:$owner,name:$name){nameWithOwner issue(number:$number){number title body}}
          work:repository(owner:$workOwner,name:$workName){nameWithOwner}
        }`,
		"-f", "owner=" + owner, "-f", "name=" + name, "-F", fmt.Sprintf("number=%d", o.number),
		"-f", "workOwner=" + workOwner, "-f", "workName=" + workName, "--jq", ".data", "--hostname", gh.ResidualHost})
	var data struct {
		Source struct {
			NameWithOwner string
			Issue         struct {
				Number      int
				Title, Body *string
			}
		}
		Work struct{ NameWithOwner string }
	}
	if result.Code != 0 || json.Unmarshal([]byte(result.Out), &data) != nil ||
		!issueRepository.MatchString(data.Source.NameWithOwner) || data.Source.Issue.Number != o.number ||
		data.Source.Issue.Title == nil || *data.Source.Issue.Title == "" || data.Source.Issue.Body == nil {
		return externalEnqueue{}, errors.New("could not read the source issue title and body")
	}
	if !strings.EqualFold(data.Work.NameWithOwner, repo.FullName) {
		return externalEnqueue{}, fmt.Errorf("could not verify the configured work repository %s; use its canonical GitHub name", repo.FullName)
	}
	source := strings.ToLower(data.Source.NameWithOwner)
	if strings.EqualFold(source, data.Work.NameWithOwner) {
		return externalEnqueue{source: source}, nil
	}
	base, _, err := c.validateBase(issue{Repo: repo, Number: o.number}, o.base)
	if err != nil {
		return externalEnqueue{}, err
	}
	approval := store.ApprovedTask{Title: *data.Source.Issue.Title, Body: *data.Source.Issue.Body}
	if o.taskFile != "" {
		path := o.taskFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		replacement, err := os.ReadFile(path)
		if err != nil {
			return externalEnqueue{}, err
		}
		if !utf8.Valid(replacement) || strings.ContainsRune(string(replacement), 0) {
			return externalEnqueue{}, errors.New("task file must be UTF-8 text without NUL bytes")
		}
		approval.OriginalBody = data.Source.Issue.Body
		approval.Body = string(replacement)
	}
	approval.Code = approval.ApprovalCode(source, repo.FullName, o.number, base)
	return externalEnqueue{source: source, base: base, number: o.number, approval: approval}, nil
}

func (t externalEnqueue) preview(out io.Writer, repo string) {
	original := t.approval.Body
	if t.approval.OriginalBody != nil {
		original = *t.approval.OriginalBody
	}
	fmt.Fprintf(out, "Source: %s\nWork repository: %s\nBase: %s\nTitle: %s\n\nSource body:\n%s\n", store.TaskIssueURL(t.source, t.number), repo, t.base, previewText(t.approval.Title), previewText(original))
	if t.approval.OriginalBody != nil {
		fmt.Fprintf(out, "\nEffective task body:\n%s\n", previewText(t.approval.Body))
	}
	fmt.Fprintf(out, "\nApproval code: %s\nRepeat the same command with --approve %s to queue the run.\n", t.approval.Code, t.approval.Code)
}

// Preserve line breaks and printable text while making control characters
// and literal backslashes distinguishable in the preview.
func previewText(text string) string {
	var out strings.Builder
	for _, r := range text {
		switch {
		case r == '\n', unicode.IsPrint(r) && r != '\\':
			out.WriteRune(r)
		default:
			quoted := strconv.QuoteRuneToASCII(r)
			out.WriteString(quoted[1 : len(quoted)-1])
		}
	}
	return out.String()
}

func (c cycle) enqueueExternal(repo config.Repository, t externalEnqueue) (string, error) {
	number := t.number
	run, err := store.NewClaim(repo.FullName, number, t.base, repo.ShortName(), c.id, time.Now())
	if err != nil {
		return "", err
	}
	run.SourceRepository, run.Approval = t.source, &t.approval
	run, err = c.db.EnqueueRun(c.ctx, run, func(selected store.LauncherRun, _ []store.LauncherRun) error {
		_, err := c.checkUnused(issue{Repo: repo, Number: number, RunID: selected.ID}, selected.Branch, selected.Worktree)
		return err
	})
	var conflict *store.ExistingRunError
	if errors.As(err, &conflict) {
		return "", c.existingRun(conflict, &issue{Snapshot: store.IssueSnapshot{State: "OPEN"}})
	}
	return run.ID, err
}
