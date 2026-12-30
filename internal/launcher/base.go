package launcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/worktree"
)

const baseLabel = "base:"

type baseRefusal string

func (e baseRefusal) Error() string { return string(e) }

func baseLabels(labels []string) []string {
	var branches []string
	for _, label := range labels {
		if value, ok := strings.CutPrefix(label, baseLabel); ok {
			branches = append(branches, value)
		}
	}
	return branches
}

// chooseBase uses the complete issue labels and an input-only Git ref check;
// remote existence and worktree eligibility are separate decisions.
func chooseBase(defaultBranch string, labels []string, flag *string, number int, checkRef func(string) (bool, error)) (branch string, explicit bool, err error) {
	choices := baseLabels(labels)
	if flag != nil && len(choices) != 0 {
		return "", true, baseRefusal("--base cannot be combined with a `base:` label")
	}
	if flag != nil {
		choices = append(choices, *flag)
	}
	switch len(choices) {
	case 0:
		branch = defaultBranch
	case 1:
		branch, explicit = choices[0], true
	default:
		return "", true, baseRefusal("more than one `base:` label")
	}
	if strings.ContainsFunc(branch, unicode.IsSpace) {
		return "", explicit, baseRefusal(fmt.Sprintf("branch %q contains whitespace", branch))
	}
	if branch == fmt.Sprintf("feat/%d", number) {
		return "", explicit, baseRefusal(fmt.Sprintf("branch %q is this issue's feature branch", branch))
	}
	err = gittext.ValidateBranch(branch, "the run base", checkRef, func(message string) error { return baseRefusal(message) })
	return branch, explicit, err
}

func (c cycle) resolveBase(i issue, flag *string) (string, bool, error) {
	return chooseBase(i.Repo.DefaultBranch, i.Labels, flag, i.Number, func(ref string) (bool, error) {
		result := worktree.RunGitContext(c.commandContext(), c.environment, ".", "check-ref-format", ref)
		switch result.Code {
		case 0, 1:
			return result.Code == 0, nil
		default:
			return false, fmt.Errorf("git check-ref-format failed: %s", strings.TrimSpace(result.Err))
		}
	})
}

func (c cycle) validateBase(i issue, flag *string) (string, string, error) {
	parent, explicit, err := c.resolveBase(i, flag)
	if err != nil {
		return "", "Keep one valid `base:<branch>` label or remove the `base:` labels to use the configured default.", err
	}
	if explicit {
		if err := c.validateOriginBase(i.Repo, parent); err != nil {
			return "", "Publish that branch, choose an existing branch, or remove the base selection to use the configured default.", err
		}
	}
	return parent, "", nil
}

func (c cycle) validateOriginBase(repo config.Repository, parent string) error {
	exists, err := worktree.OriginBranch(c.commandContext(), c.environment, repo.MainCheckout(), parent)
	if err != nil {
		return err
	}
	if !exists {
		return baseRefusal(fmt.Sprintf("branch %q is missing on origin", parent))
	}
	return nil
}

func (c cycle) validateReservedWork(i issue, reserved store.LauncherRun) (string, error) {
	if reserved.Parent == i.Repo.DefaultBranch && reserved.Branch == fmt.Sprintf("feat/%d", i.Number) {
		return "", nil
	}
	if reserved.Parent == reserved.Branch {
		return "", baseRefusal(fmt.Sprintf("branch %q is the reserved feature branch", reserved.Parent))
	}
	kind, path, err := worktree.UnusedFeature(c.commandContext(), i.Repo, reserved.Branch, reserved.Worktree, c.environment)
	if err != nil {
		return "", fmt.Errorf("could not check existing work: %w", err)
	}
	if kind != "" {
		if path != "" {
			c.log("Existing feature work for %s at %s", i.ref(), path)
		}
		return "Relocate the existing work before retrying, or remove the base selection to use the configured default.",
			baseRefusal(fmt.Sprintf("%s for branch `%s` already exists", kind, reserved.Branch))
	}
	return "", nil
}

func (c cycle) selectBase(i issue, run store.LauncherRun) (launchPlan, bool) {
	if run.Status == "ready" {
		if run.Mode() != "finite_steps" {
			c.legacy(i)
			return launchPlan{}, false
		}
		if !run.CommandQueued {
			c.authorizeReady(&i, true)
			run.ReadyEvent = i.ReadyEvent
		}
		suffixed := len(run.ID) >= 8 && run.Branch == fmt.Sprintf("feat/%d-%s", run.Issue, run.ID[:8])
		fresh := run.CommandQueued && !run.PreviouslyClaimed && (run.Parent != i.Repo.DefaultBranch || suffixed)
		return launchPlan{issue: i, run: run, reuse: !fresh}, true
	}
	if !i.ready() {
		c.log("SKIP: %s is no longer status:ready", i.ref())
		return launchPlan{}, false
	}
	if !c.authorizeReady(&i, false) {
		return launchPlan{}, false
	}

	parent, fix, err := c.validateBase(i, nil)
	if err != nil {
		var refusal baseRefusal
		if errors.As(err, &refusal) {
			c.refuseBase(i, refusal.Error(), fix)
		} else {
			c.log("WARN: %s base validation failed: %v; retrying next cycle", i.ref(), err)
		}
		return launchPlan{}, false
	}
	run, err = store.NewClaim(i.Repo.FullName, i.Number, parent, i.Repo.ShortName(), c.id, time.Now())
	if err != nil {
		c.log("ERROR: %s could not prepare claim: %v", i.ref(), err)
		return launchPlan{}, false
	}
	fix, err = c.validateReservedWork(i, run)
	if err != nil {
		var refusal baseRefusal
		if errors.As(err, &refusal) {
			c.refuseBase(i, refusal.Error(), fix)
		} else {
			c.log("WARN: %s workspace validation failed: %v", i.ref(), err)
		}
		return launchPlan{}, false
	}
	run.ReadyEvent = i.ReadyEvent
	if !c.o.dry {
		// The timeline and origin checks may have taken time. Recheck before
		// inserting a row, so withdrawal during validation leaves no run.
		current, err := c.fetch(i.Repo, i.Number)
		if err != nil || current.Snapshot.State != "OPEN" || !current.ready() || !slices.Equal(baseLabels(i.Labels), baseLabels(current.Labels)) {
			c.log("SKIP: %s is no longer eligible before claim", i.ref())
			return launchPlan{}, false
		}
		i = *current
	}
	return launchPlan{issue: i, run: run, reuse: parent == i.Repo.DefaultBranch}, true
}

func (c cycle) refuseBase(i issue, reason, fix string) {
	c.log("REFUSED: %s: %s. %s", i.ref(), reason, fix)
	if c.o.dry || i.ReadyEvent == "" {
		return
	}
	marker := "<!-- sushisoup:base-refused:" + i.ReadyEvent + " -->"
	endpoint := fmt.Sprintf("repos/%s/issues/%d/comments", i.Repo.FullName, i.Number)
	result := c.gh.Run([]string{"api", endpoint, "--paginate", "--slurp"})
	if result.Code != 0 {
		c.log("WARN: %s refusal notice comments read failed (exit %d): %s; retrying next cycle", i.ref(), result.Code, strings.TrimSpace(result.Err))
		return
	}
	found, err := hasRefusalMarker(result.Out, marker)
	if err != nil {
		c.log("WARN: %s refusal notice got invalid comment JSON: %v; retrying next cycle", i.ref(), err)
		return
	}
	if found {
		return
	}
	body := fmt.Sprintf("The launcher refused to start this issue (%s).\n\n%s\n\n%s", reason, fix, marker)
	result = c.gh.Run([]string{"issue", "comment", fmt.Sprint(i.Number), "--repo", i.Repo.FullName, "--body", body})
	if result.Code != 0 {
		c.log("WARN: %s refusal notice post failed (exit %d): %s", i.ref(), result.Code, strings.TrimSpace(result.Err))
	}
}

func hasRefusalMarker(raw, marker string) (bool, error) {
	var pages [][]struct{ Body *string }
	if err := json.Unmarshal([]byte(raw), &pages); err != nil {
		return false, err
	}
	if pages == nil {
		return false, errors.New("missing comment pages")
	}
	found := false
	for _, page := range pages {
		if page == nil {
			return false, errors.New("missing comment page")
		}
		for _, comment := range page {
			if comment.Body == nil {
				return false, errors.New("missing comment body")
			}
			found = found || strings.Contains(*comment.Body, marker)
		}
	}
	return found, nil
}
