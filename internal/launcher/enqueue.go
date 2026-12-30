package launcher

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

const runUsage = "usage: sushisoup run OWNER/REPO#N [--base BRANCH] [--config PATH]"

var runIssueReference = regexp.MustCompile(`^(?:https://github\.com/)?([A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+)(#|/issues/)([0-9]+)$`)

func parseRunArgs(args []string) (o options, base *string, err error) {
	if len(args) == 0 {
		return o, nil, errors.New(runUsage)
	}
	match := runIssueReference.FindStringSubmatch(args[0])
	if match == nil || strings.HasPrefix(args[0], "https://") != (match[2] == "/issues/") {
		return o, nil, errors.New("expected OWNER/REPO#N or a GitHub issue URL")
	}
	number, err := strconv.ParseInt(match[3], 10, 32)
	if err != nil || number <= 0 {
		return o, nil, errors.New("issue must be a positive GitHub issue number")
	}
	o.repo, o.issue = match[1], int(number)
	for remaining := args[1:]; len(remaining) > 0; {
		name, value, equals := strings.Cut(remaining[0], "=")
		remaining = remaining[1:]
		switch {
		case name != "--base" && name != "--config":
			return o, nil, fmt.Errorf("unexpected argument %q", name)
		case (name == "--base" && base != nil) || (name == "--config" && o.pathGiven):
			return o, nil, fmt.Errorf("%s may be specified only once", name)
		case !equals:
			if len(remaining) == 0 || strings.HasPrefix(remaining[0], "--") {
				return o, nil, fmt.Errorf("%s requires a value", name)
			}
			value, remaining = remaining[0], remaining[1:]
		}
		if name == "--base" {
			base = &value
		} else {
			o.path, o.pathGiven = value, true
		}
	}
	return o, base, nil
}

func RunCommand(args []string, dir string, load runtimeenv.Loader, out, errout io.Writer) int {
	return enqueueCommand(args, dir, configureDependencies(load, errout), out, errout)
}

func enqueueCommand(args []string, dir string, setup func() (Dependencies, bool), out, errout io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, runUsage)
		return 0
	}
	fail := func(err error) int {
		fmt.Fprintln(errout, err)
		return 2
	}
	o, flagBase, err := parseRunArgs(args)
	if err != nil {
		return fail(err)
	}
	d, ok := setup()
	if !ok {
		return 2
	}
	d.update = nil
	repos, path, err := discoverRepositories(dir, d, o, false, errout)
	if err != nil {
		return fail(err)
	}
	var repo config.Repository
	for _, candidate := range repos {
		if candidate.Enabled && strings.EqualFold(candidate.FullName, o.repo) {
			repo = candidate
			break
		}
	}
	if repo.FullName == "" {
		return fail(fmt.Errorf("enabled repository %s is not in %s", o.repo, path))
	}
	c := cycle{cli: d.commandContext, gh: d.GH, w: io.Discard, environment: d.Environment}
	i, err := c.fetch(repo, o.issue)
	if err != nil {
		return fail(fmt.Errorf("%s#%d: %w", repo.FullName, o.issue, err))
	}
	expectedURL := fmt.Sprintf("https://%s/%s/issues/%d", gh.ResidualHost, repo.FullName, o.issue)
	if !strings.EqualFold(i.URL, expectedURL) {
		return fail(fmt.Errorf("%s: GitHub returned an issue outside the requested coordinates", i.ref()))
	}
	c.ctx = c.commandContext()
	c.db, c.id, err = d.Open(c.ctx)
	if err != nil {
		return fail(err)
	}
	defer c.db.Close()
	id, err := c.enqueue(*i, flagBase)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintln(out, id)
	return 0
}

func (c cycle) enqueue(i issue, flagBase *string) (string, error) {
	existing, err := c.db.GetLauncherRun(c.ctx, i.Repo.FullName, i.Number)
	switch {
	case err == nil:
		return "", c.existingRun(i, existing)
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	case i.Snapshot.State != "OPEN":
		return "", fmt.Errorf("%s is not an open issue", i.ref())
	}
	parent, _, err := c.validateBase(i, flagBase)
	if err != nil {
		return "", fmt.Errorf("%s: %w", i.ref(), err)
	}
	if _, err := c.firstStartReuse(i, parent); err != nil {
		return "", fmt.Errorf("%s: %w", i.ref(), err)
	}
	run, err := store.NewQueuedRun(i.Repo.FullName, i.Number, parent, i.Repo.ShortName(), c.id)
	if err != nil {
		return "", err
	}
	run, err = c.db.EnqueueRun(c.ctx, run)
	if errors.Is(err, pgx.ErrNoRows) {
		existing, err := c.db.GetLauncherRun(c.ctx, i.Repo.FullName, i.Number)
		if err != nil {
			return "", err
		}
		return "", c.existingRun(i, existing)
	}
	return run.ID, err
}

func (c cycle) existingRun(i issue, run store.LauncherRun) error {
	message := fmt.Sprintf("%s already has run %s (status %s)", i.ref(), run.ID, run.Status)
	if store.ValidateResumeIssueState(i.Snapshot.State) == nil && c.db.CheckResumeEligibility(c.ctx, run.ID) == nil {
		message += fmt.Sprintf(". To resume it, run sushisoup resume %s", i.ref())
	}
	return errors.New(message)
}
