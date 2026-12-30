package launcher

import (
	"encoding/json"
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

const (
	fixBaseInput    = "Keep one valid `base:<branch>` label or remove the `base:` labels to use the configured default."
	fixBaseOrigin   = "Publish that branch, choose an existing branch, or remove the `base:` label to use the configured default."
	fixBaseLeftover = "Relocate the existing work before retrying, or remove the `base:` label to use the configured default."
)

func baseLabels(labels []string) []string {
	var bases []string
	for _, label := range labels {
		if value, ok := strings.CutPrefix(label, baseLabel); ok {
			bases = append(bases, value)
		}
	}
	return bases
}

// chooseBase uses the complete issue labels and an input-only Git ref check;
// remote existence and worktree eligibility are separate decisions.
func chooseBase(defaultBranch string, labels []string, flagBase *string, number int, checkRef func(string) (bool, error)) (branch string, explicit bool, err error) {
	bases := baseLabels(labels)
	switch {
	case flagBase != nil && len(bases) > 0:
		return "", true, baseRefusal("--base cannot be combined with a `base:` label")
	case len(bases) > 1:
		return "", true, baseRefusal("more than one `base:` label")
	case len(bases) == 1:
		branch, explicit = bases[0], true
	case flagBase != nil:
		branch, explicit = *flagBase, true
	default:
		branch = defaultBranch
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

func (c cycle) validateBase(i issue, flagBase *string) (parent, fix string, err error) {
	parent, explicit, err := chooseBase(i.Repo.DefaultBranch, i.Labels, flagBase, i.Number, func(ref string) (bool, error) {
		result := worktree.RunGitContext(c.commandContext(), c.environment, ".", "check-ref-format", ref)
		switch result.Code {
		case 0, 1:
			return result.Code == 0, nil
		default:
			return false, fmt.Errorf("git check-ref-format failed: %s", strings.TrimSpace(result.Err))
		}
	})
	if err != nil {
		return "", fixBaseInput, err
	}
	if explicit {
		exists, err := worktree.OriginBranch(c.commandContext(), c.environment, i.Repo.MainCheckout(), parent)
		if err != nil {
			return "", "", err
		}
		if !exists {
			return "", fixBaseOrigin, baseRefusal(fmt.Sprintf("branch %q is missing on origin", parent))
		}
	}
	return parent, "", nil
}

// firstStartReuse applies the alternate-base guard before the insert/claim.
// Worktree preparation repeats the guard after fetching.
func (c cycle) firstStartReuse(i issue, parent string) (bool, error) {
	if parent == i.Repo.DefaultBranch {
		return true, nil
	}
	kind, path, err := worktree.UnusedFeature(c.commandContext(), i.Repo, i.Number, c.environment)
	if err != nil {
		return false, fmt.Errorf("could not check existing work: %w", err)
	}
	if kind == "" {
		return false, nil
	}
	if path != "" {
		c.log("Existing feature work for %s at %s", i.ref(), path)
	}
	return false, baseRefusal(fmt.Sprintf("%s for branch `feat/%d` already exists", kind, i.Number))
}

func (c cycle) selectBase(i issue, run store.LauncherRun) (launchPlan, bool) {
	dbReady := run.Status == "ready"
	switch {
	case dbReady && run.Mode() != "finite_steps":
		c.legacy(i)
		return launchPlan{}, false
	case !dbReady && !i.ready():
		c.log("SKIP: %s is no longer status:ready", i.ref())
		return launchPlan{}, false
	case !run.FirstQueuedStart && !c.authorizeReady(&i, dbReady):
		return launchPlan{}, false
	}

	parent, reuse := run.Parent, true
	fix := fixBaseLeftover
	var err error
	if !dbReady {
		parent, fix, err = c.validateBase(i, nil)
	}
	if err == nil && (!dbReady || run.QueuedWorkspacePending) {
		fix = fixBaseLeftover
		reuse, err = c.firstStartReuse(i, parent)
	}
	if err != nil {
		var refusal baseRefusal
		switch {
		case !errors.As(err, &refusal):
			c.log("WARN: %s base validation failed: %v; retrying next cycle", i.ref(), err)
		case dbReady:
			c.log("REFUSED: %s: %s. Relocate the existing work before retrying.", i.ref(), refusal)
		default:
			c.refuseBase(i, refusal.Error(), fix)
		}
		return launchPlan{}, false
	}
	return launchPlan{issue: i, run: run, parent: parent, reuse: reuse}, true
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
