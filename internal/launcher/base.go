package launcher

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/worktree"
)

const baseLabel = "base:"

type baseRefusal string

func (e baseRefusal) Error() string { return string(e) }

// chooseBase uses the complete issue labels and an input-only Git ref check;
// remote existence and worktree eligibility are separate decisions.
func chooseBase(defaultBranch string, labels []string, number int, checkRef func(string) (bool, error)) (branch string, explicit bool, err error) {
	branch = defaultBranch
	for _, label := range labels {
		if value, ok := strings.CutPrefix(label, baseLabel); ok {
			if explicit {
				return "", true, baseRefusal("more than one `base:` label")
			}
			branch, explicit = value, true
		}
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

func (c cycle) selectBase(i issue, run store.LauncherRun) (launchPlan, bool) {
	dbReady := run.Status == "ready"
	if dbReady && run.Mode() != "finite_steps" {
		c.legacy(i)
		return launchPlan{}, false
	}
	if !dbReady && !i.ready() {
		c.log("SKIP: %s is no longer status:ready", i.ref())
		return launchPlan{}, false
	}
	if !c.authorizeReady(&i, dbReady) {
		return launchPlan{}, false
	}

	parent := run.Parent
	if !dbReady {
		var explicit bool
		var err error
		parent, explicit, err = chooseBase(i.Repo.DefaultBranch, i.Labels, i.Number, func(ref string) (bool, error) {
			result := worktree.RunGitContext(c.commandContext(), c.environment, ".", "check-ref-format", ref)
			switch result.Code {
			case 0, 1:
				return result.Code == 0, nil
			default:
				return false, fmt.Errorf("git check-ref-format failed: %s", strings.TrimSpace(result.Err))
			}
		})
		if err != nil {
			var refusal baseRefusal
			if errors.As(err, &refusal) {
				c.refuseBase(i, refusal.Error(), "Keep one valid `base:<branch>` label or remove the `base:` labels to use the configured default.")
			} else {
				c.log("WARN: %s base validation failed: %v; retrying next cycle", i.ref(), err)
			}
			return launchPlan{}, false
		}
		if explicit {
			exists, err := worktree.OriginBranch(c.commandContext(), c.environment, i.Repo.MainCheckout(), parent)
			if err != nil {
				c.log("WARN: %s: %v; retrying next cycle", i.ref(), err)
				return launchPlan{}, false
			}
			if !exists {
				c.refuseBase(i, fmt.Sprintf("branch %q is missing on origin", parent), "Publish that branch, choose an existing branch, or remove the `base:` label to use the configured default.")
				return launchPlan{}, false
			}
		}
	}
	reuse := parent == i.Repo.DefaultBranch || run.PR != nil || run.WorktreePrepared
	if !reuse {
		existing, err := worktree.UnusedFeature(c.commandContext(), i.Repo, i.Number, c.environment)
		if err != nil {
			c.log("WARN: %s could not check existing work: %v; retrying next cycle", i.ref(), err)
			return launchPlan{}, false
		}
		if existing != "" {
			fix := "Relocate the existing work before retrying, or remove the `base:` label to use the configured default."
			if dbReady {
				fix = "Relocate the existing work before retrying with the run's recorded base."
			}
			c.refuseBase(i, fmt.Sprintf("%s already exists for feature branch feat/%d", existing, i.Number), fix)
			return launchPlan{}, false
		}
	}
	return launchPlan{issue: i, parent: parent, reuse: reuse}, true
}

func (c cycle) refuseBase(i issue, reason, fix string) {
	c.log("REFUSED: %s: %s. %s", i.ref(), reason, fix)
}
