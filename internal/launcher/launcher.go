// Package launcher claims at most one issue per repository and queues finite
// planning. New runs enter through a command enqueue or a GitHub ready-label claim.
package launcher

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/selfupdate"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/worktree"
)

type Store interface {
	ListClaimCandidates(context.Context, []string) ([]store.LauncherRun, error)
	ListActive(context.Context) ([]store.LauncherRun, error)
	AcquireClaim(context.Context, store.LauncherRun) (store.LauncherRun, error)
	ClaimReady(context.Context, store.LauncherRun, time.Time) (store.LauncherRun, error)
	EnqueueRun(context.Context, store.LauncherRun, ...func(store.LauncherRun, []store.LauncherRun) error) (store.LauncherRun, error)
	CanResumeRun(context.Context, string) (bool, error)
	CancelClaim(context.Context, store.LauncherRun, string) error
	RecordIssueSnapshot(context.Context, store.LauncherRun, store.IssueSnapshot) error
	RecordTmpIgnoreWarning(context.Context, store.LauncherRun, time.Time) (bool, error)
	EnqueuePlanning(context.Context, store.LauncherRun, map[string]any) error
	Close()
}
type GitHub interface{ Run([]string) gh.Result }

type Dependencies struct {
	commandContext context.Context
	Environment    []string
	Home           func() (string, error)
	update         func(checkout, installDir string, dry bool)
	setup          func() (Dependencies, bool)
	Lookup         func(string) string
	Open           func(context.Context) (Store, store.Identity, error)
	GH             GitHub
	Post           func(url, text string) *slack.DeliveryError
}
type options struct {
	path, repo, checkout, runID           string
	issue                                 int
	pathGiven, repoGiven, issueGiven, dry bool
}
type issue struct {
	Repo             config.Repository
	Number           int
	Title, URL, Body string
	Snapshot         store.IssueSnapshot
	Labels           []string
	ReadyEvent       string
	RunID            string
}

type launchPlan struct {
	issue
	run   store.LauncherRun
	reuse bool
}

func (i issue) ref() string {
	if i.RunID != "" {
		return "run " + i.RunID
	}
	return fmt.Sprintf("%s#%d", i.Repo.FullName, i.Number)
}
func (i issue) ready() bool {
	return slices.Contains(i.Labels, "status:ready") && !slices.Contains(i.Labels, "status:in-progress") && !slices.Contains(i.Labels, "status:blocked")
}

// CheckoutPaths resolves the working directory and identifies a source checkout
// only when that directory is itself the root of a sushisoup git worktree.
func CheckoutPaths(dir string, environment []string) (cwd, checkout string, err error) {
	return CheckoutPathsContext(context.Background(), dir, environment)
}

func CheckoutPathsContext(ctx context.Context, dir string, environment []string) (cwd, checkout string, err error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("%s is not a directory", dir)
	}
	if !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return "", "", err
		}
		dir = pathutil.Join(wd, dir)
	}
	cwd, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", err
	}
	raw, err := os.ReadFile(filepath.Join(cwd, "go.mod"))
	if err != nil || !slices.ContainsFunc(strings.Split(string(raw), "\n"), func(line string) bool {
		return strings.TrimSpace(line) == "module github.com/uuta/sushisoup"
	}) {
		return cwd, "", nil
	}
	if _, err := os.Stat(filepath.Join(cwd, ".git")); err != nil {
		return cwd, "", nil
	}
	cmd := runtimeenv.Command(ctx, checkoutGitEnvironment(environment), "git", "-C", cwd, "rev-parse", "--is-inside-work-tree", "--show-prefix")
	cmd.WaitDelay = time.Second
	if output, err := cmd.Output(); err != nil || string(output) != "true\n\n" {
		return cwd, "", nil
	}
	return cwd, cwd, nil
}

func OptionalCheckout(dir string, environment ...[]string) (string, error) {
	var child []string
	if len(environment) != 0 {
		child = environment[0]
	}
	_, checkout, err := CheckoutPaths(dir, child)
	return checkout, err
}

// Clear repository-local Git settings for both the probe and self-update, so
// invocation from a Git hook still uses the repository selected by -C.
func checkoutGitEnvironment(environment []string) []string {
	if environment == nil {
		environment = os.Environ()
	}
	return slices.DeleteFunc(slices.Clone(environment), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_IMPLICIT_WORK_TREE",
			"GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
			"GIT_GRAFT_FILE", "GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE",
			"GIT_PREFIX", "GIT_SHALLOW_FILE", "GIT_NAMESPACE", "GIT_QUARANTINE_PATH":
			return true
		}
		return false
	})
}

func warnDifferentBinary(installPath string, stderr io.Writer) {
	running, err := os.Executable()
	if err != nil {
		return
	}
	running, err = filepath.EvalSymlinks(running)
	if err != nil {
		return
	}
	if !filepath.IsAbs(installPath) {
		if cwd, err := os.Getwd(); err == nil {
			installPath = pathutil.Join(cwd, installPath)
		}
	}
	if resolved, err := filepath.EvalSymlinks(installPath); err == nil {
		installPath = resolved
	} else if resolved, err := pathutil.RealPath(installPath); err == nil {
		installPath = resolved
	}
	if running != installPath {
		fmt.Fprintf(stderr, "WARN: launcher is running a different binary (%s) from the self-update target (%s)\n", running, installPath)
	}
}

func Command(args []string, dir string, load runtimeenv.Loader, out, errout io.Writer) int {
	configure := runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) Dependencies {
		return commandDependencies(env, errout)
	})
	return Run(args, dir, Dependencies{setup: configure}, out, errout)
}

func commandDependencies(env runtimeenv.Environment, errout io.Writer) Dependencies {
	child := env.Child()
	d := Dependencies{commandContext: env.CommandContext(), Lookup: env.Get, GH: gh.WithContext(env.CommandContext(), child), Post: slack.Post, Environment: child, Home: env.Home}
	d.Open = func(ctx context.Context) (Store, store.Identity, error) {
		s, e := store.OpenWithEnvironment(ctx, env)
		if e != nil {
			return nil, store.Identity{}, e
		}
		return s, s.Identity, nil
	}
	d.update = func(checkout, installDir string, dry bool) {
		temp, _ := env.ChildLookup("TMPDIR")
		selfupdate.Update(selfupdate.Options{Context: env.CommandContext(), Checkout: checkout, InstallDir: installDir, TempDir: temp, DryRun: dry, Lookup: env.Get, Environment: checkoutGitEnvironment(child), Post: slack.Post, Programs: selfupdate.Programs{Git: "git", Tar: "tar", Go: "go"}, Stderr: errout})
	}
	return d
}

// PythonHome exposes Path.home-compatible lookup for the command ports.
func PythonHome(lookup func(string) string, environment []string, accountHome func() (string, error)) (string, error) {
	return pythonHome(lookup, environment, accountHome)
}

// Path.home() uses the account directory only when HOME is absent. An empty
// HOME expands to / in the runner's Python; relative values remain relative.
func pythonHome(lookup func(string) string, environment []string, accountHome func() (string, error)) (string, error) {
	_, present := runtimeenv.EnvLookup(environment, "HOME")
	return runtimeenv.PythonHome(lookup("HOME"), present, accountHome)
}
func FindConfig(checkout, home, explicit string, given bool) (string, error) {
	if given {
		path := pathutil.Pathlib(explicit)
		if _, e := os.Stat(path); e != nil {
			return "", fmt.Errorf("Config not found: %s", path)
		}
		return path, nil
	}
	home = strings.TrimSuffix(home, "/")
	var paths []string
	if checkout != "" {
		paths = append(paths, filepath.Join(checkout, "app/config/repositories.yml"), filepath.Join(checkout, "app/config/repositories.yaml"))
	}
	paths = append(paths, pathutil.Pathlib(home+"/.config/sushisoup/repositories.yml"), pathutil.Pathlib(home+"/.config/sushisoup/repositories.yaml"))
	for _, path := range paths {
		if _, e := os.Stat(path); e == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("No config found. Pass --config or create one at %s", strings.Join(paths, " or "))
}
func Run(args []string, dir string, d Dependencies, out, errout io.Writer) (code int) {
	defer func() {
		if e := recover(); e != nil {
			fmt.Fprintln(errout, e)
			code = 1
		}
	}()
	o := options{}
	flags := flag.NewFlagSet("launcher", flag.ContinueOnError)
	flags.SetOutput(errout)
	flags.StringVar(&o.checkout, "checkout", "", "source checkout for self-update (defaults to SUSHISOUP_SOURCE_CHECKOUT or cwd)")
	flags.StringVar(&o.path, "config", "", "repositories config path (yaml or json)")
	flags.StringVar(&o.repo, "repo", "", "restrict to a single repo")
	flags.StringVar(&o.runID, "run", "", "select a queued run by ID")
	flags.Func("issue", "restrict to an issue", func(value string) error { var e error; o.issue, e = parseIssueNumber(value); return e })
	flags.BoolVar(&o.dry, "dry-run", false, "print intended actions")
	if e := flags.Parse(args); e != nil {
		if errors.Is(e, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if len(flags.Args()) != 0 {
		fmt.Fprintln(errout, "unexpected arguments")
		return 2
	}
	checkoutGiven := false
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "checkout":
			checkoutGiven = true
		case "config":
			o.pathGiven = true
		case "repo":
			o.repoGiven = true
		case "issue":
			o.issueGiven = true
		}
	})
	if o.runID != "" {
		if o.repoGiven || o.issueGiven {
			fmt.Fprintln(errout, "use --run or --repo with --issue")
			return 2
		}
		if err := store.RunSelection(o.runID, "", 0); err != nil {
			fmt.Fprintln(errout, err)
			return 2
		}
	}

	if d.setup != nil {
		var ok bool
		if d, ok = d.setup(); !ok {
			return 1
		}
	}
	if !checkoutGiven {
		o.checkout = d.Lookup("SUSHISOUP_SOURCE_CHECKOUT")
	}
	if o.checkout != "" {
		dir = o.checkout
	}
	cli := d.commandContext
	if cli == nil {
		cli = context.Background()
	}
	_, checkout, err := CheckoutPathsContext(cli, dir, d.Environment)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	if o.checkout != "" && checkout == "" {
		fmt.Fprintf(errout, "ERROR: %s is not a sushisoup checkout\n", dir)
		return 1
	}
	home := d.Lookup("HOME")
	if d.Home != nil {
		var err error
		home, err = d.Home()
		if err != nil {
			fmt.Fprintln(errout, err)
			return 1
		}
	}
	if checkout != "" && d.update != nil {
		installDir := pathutil.Join(home, ".local/share/sushisoup/bin")
		if o.checkout != "" {
			warnDifferentBinary(pathutil.Join(installDir, "sushisoup"), errout)
		}
		func() {
			defer func() {
				if e := recover(); e != nil {
					fmt.Fprintf(errout, "WARN: self-update crashed (%T: %v); continuing cycle on the already-imported code\n", e, e)
				}
			}()
			d.update(checkout, installDir, o.dry)
		}()
	}
	path, e := FindConfig(checkout, home, o.path, o.pathGiven)
	if e != nil {
		fmt.Fprintln(errout, e)
		return 1
	}
	o.path = path
	repos, e := config.LoadRepositoriesContext(cli, path, d.Environment)
	if e != nil {
		fmt.Fprintln(errout, e)
		return 1
	}
	names := []string{}
	for _, r := range repos {
		if r.Enabled && matches(r, o.repo) {
			names = append(names, r.FullName)
		}
	}
	ctx := context.Background()
	db, id, e := d.Open(ctx)
	var known, active []store.LauncherRun
	if e == nil {
		defer db.Close()
		known, e = db.ListClaimCandidates(ctx, names)
		if e == nil {
			if o.dry {
				other, _, openErr := d.Open(ctx)
				if openErr != nil {
					fmt.Fprintf(errout, "DRY: real DB unavailable for active-run count (%T); plan assumes active=0\n", openErr)
				} else {
					active, openErr = other.ListActive(ctx)
					other.Close()
					if openErr != nil {
						active = nil
						fmt.Fprintf(errout, "WARN: could not count active runs in --dry-run (%T); plan assumes active=0\n", openErr)
					}
				}
			} else {
				active, e = db.ListActive(ctx)
			}
		}
	}
	if e != nil {
		fmt.Fprintf(errout, "ERROR: could not read active agent_runs to compute capacity: %T\n       Aborting cycle without claiming (DB infra gate).\n", e)
		return 2
	}
	if o.runID != "" {
		index := slices.IndexFunc(known, func(run store.LauncherRun) bool { return strings.EqualFold(run.ID, o.runID) })
		if index < 0 {
			fmt.Fprintln(errout, "run was not found in an enabled repository")
			return 2
		}
		selected := known[index]
		known = []store.LauncherRun{selected}
		o.repo, o.issue, o.repoGiven, o.issueGiven = selected.Repo, selected.Issue, true, true
	}

	cycle := cycle{ctx: ctx, cli: cli, db: db, id: id, gh: d.GH, w: errout, o: o, lookup: d.Lookup, post: d.Post, environment: d.Environment}
	result, e := cycle.once(repos, known, len(active))
	if e != nil {
		fmt.Fprintln(errout, e)
		return 1
	}
	return result
}

// ParseIssueNumber shares the launcher's Python-compatible CLI integer syntax.
func ParseIssueNumber(value string) (int, error) { return parseIssueNumber(value) }
func parseIssueNumber(value string) (int, error) {
	value = strings.TrimSpace(value)
	if !regexp.MustCompile("^[+-]?[0-9](_?[0-9])*$").MatchString(value) {
		return 0, fmt.Errorf("invalid integer value: %q", value)
	}
	return strconv.Atoi(strings.ReplaceAll(value, "_", ""))
}

func matches(r config.Repository, name string) bool {
	return name == "" || r.FullName == name || r.ShortName() == name
}

func (c *cycle) commandContext() context.Context {
	if c.cli != nil {
		return c.cli
	}
	return context.Background()
}

type cycle struct {
	environment []string
	ctx, cli    context.Context
	db          Store
	id          store.Identity
	gh          GitHub
	w           io.Writer
	o           options
	lookup      func(string) string
	post        func(string, string) *slack.DeliveryError
	checkIgnore func(string, ...string) gh.Result
}

func (c cycle) log(format string, args ...any) { fmt.Fprintf(c.w, format+"\n", args...) }
func (c cycle) once(repos []config.Repository, known []store.LauncherRun, active int) (int, error) {
	byKey := map[string][]store.LauncherRun{}
	for _, r := range known {
		if !r.HasWritableIssue() && c.o.runID == "" {
			continue
		}
		key := fmt.Sprintf("%s#%d", r.Repo, r.Issue)
		byKey[key] = append(byKey[key], r)
	}
	if c.o.repoGiven && c.o.issueGiven {
		var selected *config.Repository
		for _, r := range repos {
			if r.FullName == c.o.repo || r.ShortName() == c.o.repo {
				copy := r
				selected = &copy
				break
			}
		}
		if selected == nil || !selected.Enabled {
			c.log("ERROR: enabled repo '%s' is not in %s", c.o.repo, c.o.path)
			return 2, nil
		}
		runs := byKey[fmt.Sprintf("%s#%d", selected.FullName, c.o.issue)]
		if len(runs) > 1 {
			c.log("%s", store.AmbiguousRuns(selected.FullName, c.o.issue, runs))
			return 2, nil
		}
		var durable store.LauncherRun
		exists := len(runs) == 1
		if exists {
			durable = runs[0]
		}
		if !exists {
			durable.Issue = c.o.issue
		}
		i, e := c.taskIssue(*selected, durable)
		if e != nil {
			c.log("WARN: pre-claim issue read failed: %v", e)
			return 2, nil
		}
		if i == nil || i.Snapshot.State != "OPEN" {
			return 2, nil
		}
		if exists && durable.Mode() != "finite_steps" {
			c.legacy(*i)
			return 2, nil
		}
		cap, e := config.LoadMaxActiveRunsContext(c.commandContext(), c.o.path, c.environment)
		if e != nil {
			return 0, e
		}
		if cap-active <= 0 {
			c.log("Capacity exhausted; no new claims this cycle.")
			return 0, nil
		}
		if (exists && durable.Status == "ready") || (i.ready() && !exists) {
			if plan, ok := c.selectBase(*i, durable); ok {
				return c.dispatch(plan)
			}
			return 0, nil
		}
		c.log("SKIP: %s has no actionable queue or DB-backed recovery state; refusing to dispatch", i.ref())
		return 0, nil
	}
	cap, e := config.LoadMaxActiveRunsContext(c.commandContext(), c.o.path, c.environment)
	if e != nil {
		return 0, e
	}
	capacity := cap - active
	var picked []string
	result := 0
	if capacity > 0 {
		for _, r := range repos {
			if len(picked) >= capacity {
				break
			}
			if !r.Enabled || !matches(r, c.o.repo) {
				continue
			}
			labeled, e := c.list(r)
			if e != nil {
				return 0, e
			}
			var candidates []store.LauncherRun
			for _, run := range known {
				if run.Repo == r.FullName && run.Status == "ready" {
					candidates = append(candidates, run)
				}
			}
			for _, number := range labeled {
				if _, exists := byKey[fmt.Sprintf("%s#%d", r.FullName, number)]; !exists {
					candidates = append(candidates, store.LauncherRun{Run: store.Run{Issue: number}})
				}
			}
			for _, run := range candidates {
				number := run.Issue
				if c.o.issueGiven && (number != c.o.issue || !run.HasWritableIssue()) {
					continue
				}
				i, err := c.taskIssue(r, run)
				if err != nil {
					c.log("WARN: pre-claim issue read failed for %s#%d: %v; retrying next cycle", r.FullName, number, err)
					continue
				}
				if i.Snapshot.State != "OPEN" {
					continue
				}
				selected, ok := c.selectBase(*i, run)
				if !ok {
					continue
				}
				picked = append(picked, i.ref())
				rc, err := c.dispatch(selected)
				if err != nil {
					c.log("ERROR: dispatch failed unexpectedly for %s: %T: %v", i.ref(), err, err)
					rc = 2
				}
				if rc != 0 {
					result = rc
				}
				break
			}
		}
	}
	if c.o.dry {
		text := strings.Join(picked, ", ")
		if text == "" {
			text = "(none)"
		}
		c.log("DRY: cycle plan (cap=%d, active=%d, capacity=%d): %s", cap, active, max(capacity, 0), text)
	}
	if capacity <= 0 {
		c.log("Capacity exhausted (max_active_runs=%d, active=%d); no new claims this cycle.", cap, active)
		return 0, nil
	}
	if len(picked) == 0 {
		c.log("No status:ready issue found.")
	}
	return result, nil
}
func stringValue(v any) string {
	if v == nil {
		return "None"
	}
	return fmt.Sprint(v)
}
func decodeIssue(r config.Repository, data map[string]any) (issue, error) {
	i := issue{Repo: r}
	switch n := data["number"].(type) {
	case float64:
		i.Number = int(n)
	case string:
		var e error
		i.Number, e = strconv.Atoi(n)
		if e != nil {
			return i, e
		}
	default:
		return i, errors.New("issue number missing")
	}
	for k, target := range map[string]*string{"title": &i.Title, "url": &i.URL, "body": &i.Body} {
		if v, ok := data[k]; ok {
			*target = stringValue(v)
		}
	}
	if raw, exists := data["labels"]; exists {
		labels, ok := raw.([]any)
		if !ok {
			return i, errors.New("invalid issue labels")
		}
		for _, v := range labels {
			label, ok := v.(map[string]any)
			if !ok {
				return i, errors.New("invalid issue label")
			}
			name, ok := label["name"].(string)
			if !ok || name == "" {
				return i, errors.New("invalid issue label name")
			}
			i.Labels = append(i.Labels, name)
		}
	}
	return i, nil
}
func (c cycle) list(r config.Repository) ([]int, error) {
	result := c.gh.Run([]string{"issue", "list", "--repo", r.FullName, "--label", "status:ready", "--state", "open", "--json", "number", "--limit", "50"})
	if result.Code != 0 {
		c.log("WARN: gh issue list failed for %s: %s", r.FullName, strings.TrimSpace(result.Err))
		return nil, nil
	}
	if strings.TrimSpace(result.Out) == "" {
		return nil, nil
	}
	var rows []struct{ Number int }
	if e := json.Unmarshal([]byte(result.Out), &rows); e != nil {
		c.log("WARN: gh issue list returned malformed JSON for %s: %v", r.FullName, e)
		return nil, nil
	}
	out := make([]int, 0, len(rows))
	for _, row := range rows {
		if row.Number <= 0 {
			return nil, errors.New("gh issue list returned an invalid issue number")
		}
		out = append(out, row.Number)
	}
	return out, nil
}

// One GraphQL response supplies both evidence and planning. Refuse truncated
// labels rather than recording an incomplete issue snapshot.
func issueReadArgs(repo string, n int, withLabels bool) []string {
	labels, filter := " labels(first:100){nodes{name} pageInfo{hasNextPage}}", `.data.repository.issue | if .labels.pageInfo.hasNextPage then error("issue labels truncated") else .labels = .labels.nodes end`
	if !withLabels {
		labels, filter = "", ".data.repository.issue"
	}
	parts := strings.SplitN(repo, "/", 2)
	args := []string{"api", "graphql", "-f", `query=query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){issue(number:$number){number title url state body lastEditedAt` + labels + `}}}`, "-f", "owner=" + parts[0], "-f", "name=" + parts[1], "-F", fmt.Sprintf("number=%d", n), "--jq", filter}
	if !withLabels {
		args = append(args, "--hostname", gh.ResidualHost)
	}
	return args
}

func (c cycle) fetch(r config.Repository, n int) (*issue, error) {
	return c.fetchIssue(r, n, true)
}

func (c cycle) fetchIssue(r config.Repository, n int, withLabels bool) (*issue, error) {
	result := c.gh.Run(issueReadArgs(r.FullName, n, withLabels))
	if result.Code != 0 {
		c.log("WARN: gh api graphql failed for %s#%d: %s", r.FullName, n, strings.TrimSpace(result.Err))
		return nil, errors.New("GitHub issue read failed")
	}
	var raw any
	if e := json.Unmarshal([]byte(result.Out), &raw); e != nil {
		c.log("WARN: gh api graphql returned malformed JSON for %s#%d: %v", r.FullName, n, e)
		return nil, errors.New("GitHub issue read returned malformed JSON")
	}
	data, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("gh api graphql returned invalid payload")
	}
	for _, field := range []string{"title", "url", "body", "state"} {
		if _, ok := data[field].(string); !ok {
			return nil, fmt.Errorf("GitHub issue read missing %s", field)
		}
	}
	if _, ok := data["labels"].([]any); withLabels && !ok {
		return nil, errors.New("GitHub issue read missing labels")
	}
	i, e := decodeIssue(r, data)
	if e != nil {
		return nil, e
	}
	if i.Number != n {
		return nil, errors.New("GitHub issue read returned wrong number")
	}
	i.Snapshot = store.IssueSnapshot{Title: i.Title, Body: i.Body, Labels: i.Labels, State: stringValue(data["state"])}
	if edited, ok := data["lastEditedAt"].(string); ok {
		at, err := time.Parse(time.RFC3339Nano, edited)
		if err != nil {
			return nil, err
		}
		i.Snapshot.LastEditedAt = &at
	}
	return &i, nil
}

// Paginate the timeline so an older ready event cannot hide a later relabel.
func (c cycle) readyEvent(i issue) (string, bool) {
	result := c.gh.Run([]string{"api", fmt.Sprintf("repos/%s/issues/%d/timeline?per_page=100", i.Repo.FullName, i.Number), "--paginate", "--jq", `.[] | select(.event == "labeled" and .label.name == "status:ready") | .id`})
	if result.Code != 0 {
		c.log("WARN: could not read status:ready label events for %s", i.ref())
		return "", false
	}
	var latest uint64
	for _, field := range strings.Fields(result.Out) {
		id, err := strconv.ParseUint(field, 10, 64)
		if err != nil || id == 0 {
			return "", false
		}
		latest = max(latest, id)
	}
	if latest == 0 {
		return "", false
	}
	return strconv.FormatUint(latest, 10), true
}

// DB-ready recovery is independently authorized; timeline evidence is best effort there.
func (c cycle) authorizeReady(i *issue, dbReady bool) bool {
	if c.o.dry || !i.ready() {
		return true
	}
	signal, ok := c.readyEvent(*i)
	if !dbReady && !ok {
		c.log("SKIP: %s has no fresh status:ready label event", i.ref())
		return false
	}
	if ok {
		i.ReadyEvent = signal
	}
	return true
}

func (c cycle) legacy(i issue) {
	c.log("ERROR: %s is a historical legacy_pm row. Active runtime will not start or recover it; operator review is required.", i.ref())
}
func (c cycle) cancel(r store.LauncherRun, reason string) error {
	if c.o.dry {
		c.log("DRY: would cancel agent_runs row for %s#%d generation=%s metadata={'cancel_reason': '%s'}", r.Repo, r.Issue, r.Generation(), reason)
		return nil
	}
	return c.db.CancelClaim(c.ctx, r, reason)
}
func (c cycle) taskIssue(repo config.Repository, run store.LauncherRun) (*issue, error) {
	if run.HasWritableIssue() {
		return c.fetch(repo, run.Issue)
	}
	if run.ApprovedTask == nil {
		return nil, errors.New("external run has no approved task")
	}
	task := run.ApprovedTask
	return &issue{Repo: repo, Number: run.Issue, RunID: run.ID, Title: task.Title, Body: task.Body,
		Snapshot: store.IssueSnapshot{Title: task.Title, Body: task.Body, State: "OPEN"}}, nil
}

func (c cycle) dispatch(i launchPlan) (int, error) {
	run := i.run
	dbReady := run.Status == "ready"
	var e error
	title := i.Title
	if !run.HasWritableIssue() {
		title = previewText(title)
	}
	c.log("Claiming %s \"%s\"", i.ref(), title)
	current := &i.issue
	if c.o.dry {
		c.log("DRY: would acquire agent_runs claim lease for %s (worktree_basename=%s, tmux_window=%s)", i.ref(), run.Worktree, run.Window)
	} else {
		if dbReady {
			run, e = c.db.ClaimReady(c.ctx, run, time.Now())
		} else {
			run, e = c.db.AcquireClaim(c.ctx, run)
		}
		if e != nil {
			c.log("ERROR: DB claim failed for %s: %T: %v\n       Aborting dispatch before GitHub label mutation or terminal work.", i.ref(), e, e)
			return 2, nil
		}
		current, e = c.taskIssue(i.Repo, run)
		if e != nil {
			c.log("WARN: issue snapshot read failed for %s: %v", i.ref(), e)
			return 0, c.cancel(run, "issue_snapshot_read_failed")
		}
		if e := c.db.RecordIssueSnapshot(c.ctx, run, current.Snapshot); e != nil {
			c.log("WARN: issue snapshot write failed for %s: %v", i.ref(), e)
			return 0, c.cancel(run, "issue_snapshot_write_failed")
		}
		if current.Snapshot.State != "OPEN" || (!dbReady && !current.ready()) {
			c.log("SKIP: %s is closed or no longer eligible after claim (state %s)", i.ref(), current.Snapshot.State)
			return 0, c.cancel(run, "github_reverification_failed")
		}
	}
	tree, e := worktree.PrepareRunContext(c.commandContext(), i.Repo, run.Issue, run.Parent, run.Branch, run.Worktree, i.reuse, c.o.dry, c.w, c.environment)
	if e != nil {
		c.log("ERROR: workspace preparation failed for %s: %T: %v\n       Aborting dispatch before GitHub label mutation and terminal work.", i.ref(), e, e)
		return 2, c.cancel(run, "workspace_preparation_failed")
	}
	if run.Mode() != "finite_steps" {
		c.legacy(i.issue)
		return 2, nil
	}
	if run.PR != nil {
		c.log("OK: resumed PR #%d for %s; the PR watcher owns review/CI recovery", *run.PR, i.ref())
		return 0, nil
	}
	missingDryWorktree := false
	if c.o.dry {
		_, err := os.Stat(tree)
		missingDryWorktree = errors.Is(err, os.ErrNotExist)
	} else {
		c.warnTmpIgnore(run, tree)
	}
	var base string
	if !missingDryWorktree {
		head := worktree.RunGitContext(c.commandContext(), c.environment, tree, "merge-base", "refs/remotes/origin/"+run.Parent, "HEAD")
		base = strings.TrimSpace(head.Out)
		if head.Code != 0 || !regexp.MustCompile("^[0-9a-f]{40,64}$").MatchString(base) {
			if e := c.cancel(run, "starting_head_unavailable"); e != nil {
				return 0, e
			}
			c.log("ERROR: could not pin the Engineer assignment base SHA")
			return 2, nil
		}
	}
	if c.o.dry {
		c.log("DRY: would enqueue finite planning step for %s; no PM pane would be created", i.ref())
		return 0, nil
	}
	input := map[string]any{"repository": i.Repo.FullName, "issue": i.Number, "issue_title": current.Title, "issue_url": current.URL, "issue_contract": current.Body, "worktree": tree, "branch": run.Branch, "parent_branch": run.Parent, "base_sha": base, "required_outcome": requiredOutcome}
	if !run.HasWritableIssue() {
		delete(input, "issue")
		delete(input, "issue_url")
		input["run_id"] = run.ID
		input["task_instructions"] = run.TaskSource.ExternalTaskInstructions(run.ID)
	}
	if e := c.db.EnqueuePlanning(c.ctx, run, input); e != nil {
		if err := c.cancel(run, "finite_planning_enqueue_failed"); err != nil {
			return 0, err
		}
		code := fmt.Sprintf("%T", e)
		if p, ok := e.(*store.PlanningError); ok {
			code = p.Code
		}
		c.log("ERROR: finite planning enqueue failed for %s: %s; claim was released", i.ref(), code)
		return 2, nil
	}
	c.log("OK: queued finite planning for %s; no persistent PM pane was created", i.ref())
	return 0, nil
}

const requiredOutcome = "Supplement only what is not written in the Issue; do not rewrite Issue content. No supplement is needed when the Issue is complete. Otherwise provide supplements, or a specific human-attention reason for an unresolved product or permission question. Successful work must submit a typed candidate for the pinned assignment and must not choose or start a reviewer."
