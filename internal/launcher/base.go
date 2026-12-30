package launcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/uuta/sushisoup/internal/worktree"
)

func chooseBase(defaultBranch string, labels []string, number int) (branch string, explicit bool, err error) {
	branch = defaultBranch
	for _, label := range labels {
		name, matches := strings.CutPrefix(label, "base:")
		if !matches {
			continue
		}
		if explicit {
			return "", true, errors.New("the issue has more than one `base:` label")
		}
		branch, explicit = name, true
	}
	// Preflight checks the full Git ref. The stored parent must be whitespace-free.
	switch {
	case !explicit:
		return branch, false, nil
	case branch == "" || strings.ContainsRune(branch, 0) || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "+"):
		return "", true, errors.New("the `base:` label has an empty or unsafe branch name")
	case strings.ContainsFunc(branch, unicode.IsSpace):
		return "", true, errors.New("the run's base branch name must not contain whitespace")
	case branch == fmt.Sprintf("feat/%d", number):
		return "", true, errors.New("the `base:` label names this issue's own feature branch")
	default:
		return branch, true, nil
	}
}

func (c cycle) firstClaim(i *issue) bool {
	if i.Snapshot.State != "OPEN" || !i.ready() {
		c.log("SKIP: %s has no actionable queue state", i.ref())
		return false
	}
	if !c.authorizeReady(i, false) {
		return false
	}
	base, explicit, refusal := chooseBase(i.Repo.DefaultBranch, i.Labels, i.Number)
	var retry error
	if refusal == nil && explicit {
		refusal, retry = c.checkBase(*i, base)
	}
	if refusal != nil {
		c.reportBaseRefusal(*i, refusal)
		return false
	}
	if retry != nil {
		c.log("WARN: could not check base %q for %s; retrying next cycle: %v", base, i.ref(), retry)
		return false
	}
	i.Parent = base
	return true
}

func (c cycle) checkBase(i issue, base string) (refusal, retry error) {
	ctx, main := c.commandContext(), i.Repo.MainCheckout()
	ref := "refs/heads/" + base
	valid := worktree.RunGitContext(ctx, c.environment, main, "check-ref-format", ref)
	switch {
	case valid.Code == 1 && valid.Out == "" && valid.Err == "":
		return errors.New("the `base:` label does not name a valid Git branch"), nil
	case valid.Code != 0:
		return nil, fmt.Errorf("git check-ref-format failed: %s", strings.TrimSpace(valid.Err))
	}
	exists, baseErr := c.originHasHead(main, ref)
	if baseErr == nil && !exists {
		return errors.New("the branch named by the `base:` label is missing from origin"), nil
	}
	if base == i.Repo.DefaultBranch {
		return nil, baseErr
	}
	leftover, localErr := worktree.LocalLeftover(ctx, i.Repo, i.Number, c.environment)
	var featureErr error
	if leftover == "" {
		feature := fmt.Sprintf("feat/%d", i.Number)
		var found bool
		found, featureErr = c.originHasHead(main, "refs/heads/"+feature)
		if found {
			leftover = "an existing origin branch " + feature
		}
	}
	if leftover != "" {
		return fmt.Errorf("a non-default base cannot reuse %s", leftover), nil
	}
	if err := errors.Join(baseErr, localErr, featureErr); err != nil {
		return nil, err
	}
	// Fetching to a symbolic tracking ref could update its target instead.
	tracking := worktree.RunGitContext(ctx, c.environment, main, "symbolic-ref", "--quiet", "refs/remotes/origin/"+base)
	switch tracking.Code {
	case 0:
		return nil, errors.New("the chosen base's local tracking ref is symbolic")
	case 1:
		return nil, nil
	default:
		return nil, errors.New("could not check the chosen base's local tracking ref")
	}
}

var objectID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

const originProbeTimeout = 20 * time.Second

func (c cycle) originHasHead(main, ref string) (bool, error) {
	ctx, cancel := context.WithTimeout(c.commandContext(), originProbeTimeout)
	defer cancel()
	result := worktree.RunGitContext(ctx, c.environment, main, "ls-remote", "--exit-code", "--heads", "origin", ref)
	if ctx.Err() != nil {
		return false, fmt.Errorf("git ls-remote for %s: %w", ref, ctx.Err())
	}
	output := strings.TrimSuffix(result.Out, "\n")
	if result.Code == 2 && output == "" && result.Err == "" {
		return false, nil
	}
	if result.Code != 0 {
		return false, fmt.Errorf("git ls-remote for %s failed (exit %d)", ref, result.Code)
	}
	found := false
	for _, line := range strings.Split(output, "\n") {
		oid, name, ok := strings.Cut(line, "\t")
		if !ok || !objectID.MatchString(oid) || !strings.HasPrefix(name, "refs/heads/") || strings.ContainsAny(name, " \t\r") {
			return false, fmt.Errorf("unclear origin response for %s", ref)
		}
		// ls-remote patterns also match ref suffixes at slash boundaries.
		if name == ref {
			if found {
				return false, fmt.Errorf("duplicate origin response for %s", ref)
			}
			found = true
		} else if !strings.HasSuffix(name, "/"+ref) {
			return false, fmt.Errorf("unexpected origin ref for %s", ref)
		}
	}
	return found, nil
}

func (c cycle) reportBaseRefusal(i issue, reason error) {
	c.log("SKIP: %s base refused: %v", i.ref(), reason)
	if c.o.dry {
		return
	}
	type githubUser struct{ ID int64 }
	var actor githubUser
	identity := c.gh.Run([]string{"api", "user"})
	if identity.Code != 0 || json.Unmarshal([]byte(identity.Out), &actor) != nil || actor.ID <= 0 {
		c.log("WARN: could not identify the GitHub actor for base refusal comments on %s", i.ref())
		return
	}
	marker := "<!-- sushisoup:base-refusal ready-event=" + i.ReadyEvent + " -->"
	endpoint := fmt.Sprintf("repos/%s/issues/%d/comments", i.Repo.FullName, i.Number)
	result := c.gh.Run([]string{"api", "--paginate", "--slurp", endpoint + "?per_page=100"})
	var pages [][]struct {
		Body *string
		User githubUser
	}
	if result.Code != 0 || json.Unmarshal([]byte(result.Out), &pages) != nil || len(pages) == 0 {
		c.log("WARN: could not look up base refusal comments for %s", i.ref())
		return
	}
	for _, page := range pages {
		if page == nil {
			c.log("WARN: invalid base refusal comment page for %s", i.ref())
			return
		}
		for _, comment := range page {
			if comment.Body == nil {
				c.log("WARN: invalid base refusal comment for %s", i.ref())
				return
			}
			if comment.User.ID == actor.ID && strings.Contains(*comment.Body, marker) {
				return
			}
		}
	}
	body := fmt.Sprintf("Sushisoup did not start this issue because %s. Keep one `base:<branch>` label naming an existing origin branch, or remove all `base:` labels to use the configured default. If feature work already exists, reconcile it manually before choosing a non-default base. Correcting the labels is enough to retry.\n\n%s", reason, marker)
	result = c.gh.Run([]string{"api", "--method", "POST", endpoint, "-f", "body=" + body})
	if result.Code != 0 {
		c.log("WARN: could not post base refusal comment for %s", i.ref())
	}
}
