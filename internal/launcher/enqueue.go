package launcher

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

var issueRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)

func ParseIssueReference(ref string) (string, int, error) {
	repo, number, ok := strings.Cut(ref, "#")
	if !ok || !issueRepository.MatchString(repo) {
		return "", 0, errors.New("expected <owner/repo>#<issue>")
	}
	n, err := ParseIssueNumber(number)
	if err != nil || n <= 0 {
		return "", 0, errors.New("issue must be a positive integer")
	}
	return repo, n, nil
}

const runUsage = "usage: sushisoup run OWNER/REPO#N [--base BRANCH] [--config PATH]\n       sushisoup run https://github.com/OWNER/REPO/issues/N --repo OWNER/FORK [--base BRANCH] [--task-file PATH] [--approve CODE] [--config PATH]"

type enqueueOptions struct {
	repo, path                  string
	workRepo, taskFile, approve string
	number                      int
	base                        *string
	configGiven, approveGiven   bool
}

func parseEnqueue(args []string) (enqueueOptions, error) {
	var o enqueueOptions
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&o.workRepo, "repo", "", "work repository")
	flags.StringVar(&o.taskFile, "task-file", "", "replacement task body")
	flags.StringVar(&o.approve, "approve", "", "approval code from the preview")
	flags.StringVar(&o.path, "config", "", "repositories config path")
	flags.Func("base", "run base branch", func(value string) error {
		if o.base != nil {
			return errors.New("--base may be specified only once")
		}
		o.base = &value
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() == 0 {
		return o, errors.New(runUsage)
	}
	ref := flags.Arg(0)
	if err := flags.Parse(flags.Args()[1:]); err != nil {
		return o, err
	}
	if flags.NArg() != 0 {
		return o, errors.New(runUsage)
	}
	flags.Visit(func(f *flag.Flag) {
		o.configGiven = o.configGiven || f.Name == "config"
		o.approveGiven = o.approveGiven || f.Name == "approve"
	})

	if strings.Contains(ref, "://") {
		u, err := url.Parse(ref)
		if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, gh.ResidualHost) || u.User != nil {
			return o, errors.New("expected a github.com issue URL")
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) != 4 || parts[2] != "issues" || parts[3] == "" || strings.Trim(parts[3], "0123456789") != "" {
			return o, errors.New("expected a github.com issue URL")
		}
		ref = parts[0] + "/" + parts[1] + "#" + parts[3]
	}
	var err error
	o.repo, o.number, err = ParseIssueReference(ref)
	return o, err
}

func RunCommand(args []string, dir string, load runtimeenv.Loader, out, errout io.Writer) int {
	return runEnqueue(args, dir, func() (Dependencies, error) {
		env, err := load()
		if err != nil {
			return Dependencies{}, err
		}
		return commandDependencies(env, errout), nil
	}, out, errout)
}

func runEnqueue(args []string, dir string, load func() (Dependencies, error), out, errout io.Writer) int {
	refuse := func(err error) int {
		fmt.Fprintf(errout, "run: %v\n", err)
		return 2
	}
	o, err := parseEnqueue(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, runUsage)
		return 0
	}
	if err != nil {
		return refuse(err)
	}
	d, err := load()
	if err != nil {
		return refuse(err)
	}
	id, err := enqueueCommand(o, dir, d, out)
	if err != nil {
		return refuse(err)
	}
	if id != "" {
		fmt.Fprintln(out, id)
	}
	return 0
}

func enqueueCommand(o enqueueOptions, dir string, d Dependencies, out io.Writer) (string, error) {
	ctx := d.commandContext
	child := d.Environment
	home, err := d.Home()
	if err != nil {
		return "", err
	}
	var checkout string
	if !o.configGiven {
		_, checkout, err = CheckoutPathsContext(ctx, dir, child)
		if err != nil {
			return "", err
		}
	}
	path, err := FindConfig(checkout, home, o.path, o.configGiven)
	if err != nil {
		return "", err
	}
	repos, err := config.LoadRepositoriesContext(ctx, path, child)
	if err != nil {
		return "", err
	}
	target := o.workRepo
	if target == "" {
		target = o.repo
	}
	for _, repo := range repos {
		if !repo.Enabled || !strings.EqualFold(repo.FullName, target) {
			continue
		}
		c := cycle{ctx: ctx, cli: ctx, gh: d.GH, w: io.Discard, environment: child}
		var external *externalEnqueue
		if !strings.EqualFold(o.repo, repo.FullName) {
			task, err := c.externalTask(o, dir, repo)
			if err != nil {
				return "", err
			}
			if !strings.EqualFold(task.source, repo.FullName) {
				if o.approve != task.approval.Code {
					task.preview(out, repo.FullName)
					if o.approveGiven {
						return "", errors.New("approval code does not match the current task")
					}
					return "", nil
				}
				external = &task
			}
		}
		if external == nil && (o.approveGiven || o.taskFile != "") {
			return "", errors.New("--approve and --task-file require an external source")
		}
		db, id, err := d.Open(ctx)
		if err != nil {
			return "", fmt.Errorf("could not open runner database (%T)", err)
		}
		defer db.Close()
		c.db, c.id = db, id
		if external != nil {
			return c.enqueueExternal(repo, *external)
		}
		return c.enqueue(repo, o.number, o.base)
	}
	return "", fmt.Errorf("repository %s is not enabled in %s", target, path)
}

func (c cycle) enqueue(repo config.Repository, number int, base *string) (string, error) {
	i, err := c.fetch(repo, number)
	if err != nil {
		return "", err
	}
	if i.Snapshot.State != "OPEN" {
		return "", fmt.Errorf("%s must be open", i.ref())
	}
	parent, _, err := c.validateBase(*i, base)
	if err != nil {
		return "", err
	}
	run, err := store.NewClaim(repo.FullName, number, parent, repo.ShortName(), c.id, time.Now())
	if err != nil {
		return "", err
	}
	run, err = c.db.EnqueueRun(c.ctx, run, func(selected store.LauncherRun, siblings []store.LauncherRun) error {
		if err := c.checkSiblingPRs(repo, number, siblings); err != nil {
			return err
		}
		current, err := c.fetch(repo, number)
		if err != nil {
			return err
		}
		if current.Snapshot.State != "OPEN" {
			return fmt.Errorf("%s must be open", i.ref())
		}
		if !slices.Equal(baseLabels(current.Labels), baseLabels(i.Labels)) {
			return fmt.Errorf("%s base selection changed while the request was queued; retry", i.ref())
		}
		if selected.Parent != repo.DefaultBranch || selected.Branch != fmt.Sprintf("feat/%d", number) {
			_, err = c.checkUnused(*i, selected.Branch, selected.Worktree)
		}
		return err
	})
	var conflict *store.ExistingRunError
	if errors.As(err, &conflict) {
		return "", c.existingRun(conflict, i)
	}
	return run.ID, err
}

// Admission and projection share the issue lock. Check published sibling PRs
// before the final issue-state read, since a legacy PR may have just merged.
func (c cycle) checkSiblingPRs(repo config.Repository, issue int, siblings []store.LauncherRun) error {
	git := basesync.Runner{Environment: c.environment}
	owner, _, _ := strings.Cut(repo.FullName, "/")
	for _, sibling := range siblings {
		if sibling.Status == "done" || sibling.Status == "cancelled" {
			continue
		}
		result := c.gh.Run([]string{"api", "--method", "GET", "--paginate", "--slurp", "repos/" + repo.FullName + "/pulls",
			"-f", "state=open", "-f", "head=" + owner + ":" + sibling.Branch, "-f", "per_page=100"})
		var pages [][]struct {
			Number int
			Title  string
			Body   string
			Head   struct{ SHA string }
			Base   struct{ SHA string }
		}
		if result.Code != 0 || json.Unmarshal([]byte(result.Out), &pages) != nil || len(pages) == 0 {
			return fmt.Errorf("could not verify open PRs on %s before queuing another base", sibling.Branch)
		}
		for _, page := range pages {
			for _, pr := range page {
				if pr.Number <= 0 {
					return fmt.Errorf("could not verify open PRs on %s before queuing another base", sibling.Branch)
				}
				if basesync.NonClosingIssueReferences(pr.Title, repo.FullName, issue) != pr.Title ||
					basesync.NonClosingIssueReferences(pr.Body, repo.FullName, issue) != pr.Body {
					return fmt.Errorf("PR #%d can close %s#%d; replace its closing reference with a non-closing reference before queuing another base", pr.Number, repo.FullName, issue)
				}
				if err := git.CheckPublishedIssueCommits(repo.MainCheckout(), pr.Head.SHA, pr.Base.SHA, repo.FullName, issue); err != nil {
					return fmt.Errorf("cannot queue another base while PR #%d is open: %w", pr.Number, err)
				}
			}
		}
	}
	return nil
}

func (c cycle) existingRun(conflict *store.ExistingRunError, i *issue) error {
	r := conflict.Run
	if r.Status != "blocked" && r.Status != "cancelled" {
		return conflict
	}
	if ok, err := c.db.CanResumeRun(c.ctx, r.ID); err != nil || !ok {
		return conflict
	}
	if i.Snapshot.State == "OPEN" {
		return fmt.Errorf("%w. To continue, use sushisoup resume --run %s", conflict, r.ID)
	}
	return conflict
}
