package slicer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/runtimeenv"
)

type githubClient struct {
	ctx  context.Context
	repo string
	env  []string
}

type issueView struct {
	ID, Title, Body, State string
	Labels                 []struct{ Name string }
}

type createdIssue struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

func (g githubClient) run(body string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(g.ctx, 30*time.Second)
	defer cancel()
	cmd := runtimeenv.Command(ctx, g.env, "gh", args...)
	cmd.Stdin = strings.NewReader(body)
	cmd.WaitDelay = time.Second
	raw, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) != 0 {
			return nil, fmt.Errorf("gh: %w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("gh: %w", err)
	}
	return raw, nil
}

func (g githubClient) openIssue(number int) (issueView, error) {
	raw, err := g.run("", "issue", "view", strconv.Itoa(number), "--repo="+g.repo, "--json=id,title,body,state,labels")
	if err != nil {
		return issueView{}, fmt.Errorf("view issue #%d: %w", number, err)
	}
	var issue issueView
	if err = json.Unmarshal(raw, &issue); err != nil {
		return issueView{}, fmt.Errorf("decode issue #%d: %w", number, err)
	}
	if issue.State != "OPEN" {
		return issueView{}, fmt.Errorf("issue #%d must be OPEN (got %q)", number, issue.State)
	}
	return issue, nil
}

func (g githubClient) createIssue(title, body string) (createdIssue, error) {
	args := []string{"issue", "create", "--repo=" + g.repo, "--title=" + title, "--body-file=-"}
	if err := checkCreateArgs(args[2:]); err != nil {
		return createdIssue{}, err
	}
	raw, err := g.run(body, args...)
	if err != nil {
		return createdIssue{}, err
	}
	address := strings.TrimSpace(string(raw))
	u, err := url.Parse(address)
	if err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		prefix, number, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/issues/")
		if n, err := strconv.Atoi(number); err == nil && n > 0 && strings.EqualFold(prefix, g.repo) {
			return createdIssue{Number: n, URL: address}, nil
		}
	}
	return createdIssue{}, errors.New("gh did not return a valid issue URL for the configured repository")
}

// Creation accepts only the fields we explicitly populate. This also guards
// against any new label flag, regardless of the spelling of the workflow label.
func checkCreateArgs(args []string) error {
	for _, arg := range args {
		name, _, hasValue := strings.Cut(arg, "=")
		if !hasValue {
			return errors.New("unexpected issue creation argument")
		}
		switch name {
		case "--repo", "--title", "--body-file":
		default:
			return fmt.Errorf("unexpected issue creation option %q; labels are forbidden", name)
		}
	}
	return nil
}

func (g githubClient) linkIssue(parent string, child createdIssue) error {
	const mutation = `mutation($parent: ID!, $child: String!) {
		addSubIssue(input: {issueId: $parent, subIssueUrl: $child}) {
			issue { id }
			subIssue { number }
		}
	}`
	raw, err := g.run("", "api", "graphql", "-f", "query="+mutation, "-f", "parent="+parent, "-f", "child="+child.URL)
	if err != nil {
		return err
	}
	var result struct {
		Errors []json.RawMessage
		Data   struct {
			AddSubIssue struct {
				Issue    struct{ ID string }
				SubIssue struct{ Number int }
			}
		}
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("decode sub-issue link: %w", err)
	}
	link := result.Data.AddSubIssue
	if len(result.Errors) != 0 || link.Issue.ID != parent || link.SubIssue.Number != child.Number {
		return errors.New("GitHub did not confirm the sub-issue link")
	}
	return nil
}

func (g githubClient) publish(o options, draft plan, source, parent issueView) ([]createdIssue, error) {
	var created []createdIssue
	for _, contract := range draft.Slices {
		dependencies := make([]string, 0, len(contract.dependencies))
		for _, dep := range contract.dependencies {
			dependencies = append(dependencies, issueRef(created[dep].Number))
		}
		issue, err := g.createIssue(contract.Title, renderBody(contract, dependencies))
		if err != nil {
			return created, fmt.Errorf("create %q: %w (verify GitHub before retrying). Confirmed created issues: %s",
				contract.Title, err, createdRefs(created))
		}
		created = append(created, issue)
		if parent.ID != "" {
			if err := g.linkIssue(parent.ID, issue); err != nil {
				return created, fmt.Errorf("link #%d under parent #%d: %w. Confirmed created issues: %s",
					issue.Number, o.parent, err, createdRefs(created))
			}
		}
	}
	if o.source != 0 && slices.ContainsFunc(source.Labels, func(label struct{ Name string }) bool {
		return strings.EqualFold(label.Name, "observation")
	}) {
		body := "Drafted vertical slices for this observation: " + createdRefs(created) + "."
		if _, err := g.run(body, "issue", "comment", strconv.Itoa(o.source), "--repo="+g.repo, "--body-file=-"); err != nil {
			return created, fmt.Errorf("comment on observation #%d: %w. Confirmed created issues: %s",
				o.source, err, createdRefs(created))
		}
	}
	return created, nil
}

func issueRef(number int) string { return "#" + strconv.Itoa(number) }

func createdRefs(created []createdIssue) string {
	if len(created) == 0 {
		return "none"
	}
	refs := make([]string, 0, len(created))
	for _, issue := range created {
		refs = append(refs, issueRef(issue.Number))
	}
	return strings.Join(refs, ", ")
}
