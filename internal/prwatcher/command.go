package prwatcher

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/prwatcher/cleanup"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

// One opened session supplies both consumers and is closed by the command.
type watcherSession interface {
	Store
	cleanup.Store
}

type watcherHerdr interface {
	Herdr
	cleanup.Herdr
}

type WatcherDependencies struct {
	requireConfig bool
	setup         func() (WatcherDependencies, bool)
	live          *runtimeenv.Environment
	Open          func() (watcherSession, error)
	Home          func() (string, error)
	Pass          PassDependencies
	Merge         MergeObserver
	Herdr         func(string, string) (watcherHerdr, error)
}

func WatcherCommand(args []string, load runtimeenv.Loader, out, stderr io.Writer) int {
	return watcherCommand(args, load, false, out, stderr)
}

// SupervisedWatcherCommand requires the pinned config on every pass.
func SupervisedWatcherCommand(args []string, load runtimeenv.Loader, out, stderr io.Writer) int {
	return watcherCommand(args, load, true, out, stderr)
}

func watcherCommand(args []string, load runtimeenv.Loader, requireConfig bool, out, stderr io.Writer) int {
	configure := runtimeenv.Configure(load, stderr, func(env runtimeenv.Environment) WatcherDependencies {
		return WatcherDependencies{requireConfig: requireConfig, live: &env, Home: env.Home, Open: func() (watcherSession, error) {
			return store.OpenWithEnvironment(env.CommandContext(), env)
		}}
	})
	return RunWatcher(args, ".", WatcherDependencies{setup: configure}, out, stderr)
}

// LoadWatchSettings preserves disabled rows and Python dict's last duplicate wins.
func LoadWatchSettings(checkout, home, path string, given bool, environment ...[]string) (map[string]config.Repository, error) {
	return loadWatchSettings(context.Background(), checkout, home, path, given, environment...)
}

func loadWatchSettings(ctx context.Context, checkout, home, path string, given bool, environment ...[]string) (map[string]config.Repository, error) {
	discovered, e := launcher.FindConfig(checkout, home, path, given)
	var repos []config.Repository
	if e == nil {
		repos, e = config.LoadRepositoriesContext(ctx, discovered, environment...)
	}
	if e != nil {
		class := reviewprotocol.ClassConfigError
		if strings.HasPrefix(e.Error(), "invalid JSON config:") {
			class = reviewprotocol.ClassJSONDecodeError
		}
		if discovered == "" {
			class = reviewprotocol.ClassFileNotFoundError
		}
		var fs *os.PathError
		if errors.As(e, &fs) {
			class = reviewprotocol.ClassFileNotFoundError
		}
		return nil, reviewprotocol.NewError(class, e.Error())
	}
	result := make(map[string]config.Repository, len(repos))
	for _, r := range repos {
		result[r.FullName] = r
	}
	return result, nil
}

func RunWatcher(args []string, cwd string, d WatcherDependencies, out, stderr io.Writer) (code int) {
	// Like Python, emit diagnostics as they occur; status lines follow only
	// after both scans succeed (issue #243 Command step 6).
	fail := func(e error) int { fmt.Fprintf(stderr, "ERROR: %s: %s\n", watcherrors.Class(e), e); return 1 }
	defer func() {
		if p := recover(); p != nil {
			e, ok := p.(error)
			if !ok {
				e = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprint(p))
			}
			code = fail(e)
		}
	}()
	f := flag.NewFlagSet("pr-watcher", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.Bool("once", false, "run one pass and exit")
	path := f.String("config", "", "repositories config path")
	if e := f.Parse(args); e != nil {
		if e == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if len(f.Args()) != 0 {
		fmt.Fprintln(stderr, "pr-watcher: unexpected arguments")
		return 2
	}
	if d.setup != nil {
		var ok bool
		if d, ok = d.setup(); !ok {
			return 1
		}
	}
	var child []string
	cli := context.Background()
	if d.live != nil {
		child = d.live.Child()
		cli = d.live.CommandContext()
	}
	serviceCwd, tipsCheckout, e := launcher.CheckoutPathsContext(cli, cwd, child)
	if e != nil {
		fmt.Fprintln(stderr, e)
		return 1
	}
	db, e := d.Open()
	if e != nil {
		fmt.Fprintf(stderr, "ERROR: %s: could not open store\n", watcherrors.Class(e))
		return 1
	}
	defer db.Close()
	home := d.Home
	if home == nil {
		home = func() (string, error) { return launcher.PythonHome(os.Getenv, os.Environ(), runtimeenv.AccountHome) }
	}
	h, e := home()
	if e != nil {
		return fail(e)
	}
	given := false
	f.Visit(func(v *flag.Flag) {
		if v.Name == "config" {
			given = true
		}
	})
	repos, e := loadWatchSettings(cli, tipsCheckout, h, *path, given, child)
	if e != nil {
		if d.requireConfig || tipsCheckout == "" {
			fmt.Fprintf(stderr, "ERROR: PR watcher could not load repositories config: %s: %s\n", watcherrors.Class(e), e)
			return 1
		}
		fmt.Fprintf(stderr, "WARN: PR watcher could not load repositories config; no required-reviewer gate applied and default importance threshold used: %s: %s\n", watcherrors.Class(e), e)
	}
	factory := d.Herdr
	if d.live != nil {
		factory = liveHerdrFactory(*d.live, serviceCwd)
	}
	if factory == nil {
		factory = func(session, engine string) (watcherHerdr, error) { return liveHerdr(session, engine, serviceCwd) }
	}
	pass := d.Pass
	pass.DB = db
	pass.Repositories = repos
	pass.Stderr = stderr
	configureLivePass(&pass, db, repos, tipsCheckout, serviceCwd, stderr, d.live, factory)
	observer := d.Merge
	if observer == nil {
		observer = &MergeClient{GitHub: gh.WithContext(cli, child)}
	}
	completed, e := ReconcileMerges(db, repos, observer, pass.Notifier, stderr)
	if e != nil {
		return fail(e)
	}
	updated, e := CheckOnce(pass)
	if e != nil {
		return fail(e)
	}
	cleanup.SweepFinishedWorkspaces(db, repos, func(session, engine string) (cleanup.Herdr, error) {
		return factory(session, engine)
	}, stderr)
	cleanup.SweepFinishedWorktrees(cli, db, repos, observer, stderr, child)
	for _, rows := range [][]*store.WatcherRun{completed, updated} {
		for _, row := range rows {
			if _, e = fmt.Fprintf(stderr, "%s#%s: status=%s pr=%s\n", row.Repository, strconv.Itoa(row.Issue), row.Status, watcherPRText(row.PRNumber)); e != nil {
				return fail(reviewprotocol.NewError(reviewprotocol.ClassOSError, e.Error()))
			}
		}
	}
	return 0
}

type livePassVerifier struct{ verify AddressedVerifier }

func (v livePassVerifier) VerifyAddressedCommit(repo string, pr int, sha, at, path string) (string, error) {
	return v.verify(repo, pr, sha, at, path)
}

type liveCI struct{ client *Client }

func (v liveCI) ValidateCIRetry(run *store.WatcherRun, r PRReality, c RequiredCheck) (*ActionsJobObservation, error) {
	pr, e := strconv.Atoi(r.PRNumber)
	if e != nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassOverflowError, e.Error())
	}
	o, e := v.client.LiveValidateCIRetry(run.Repository, pr, r.HeadSHA, c)
	return &o, e
}
func (v liveCI) RetryCI(run *store.WatcherRun, c RequiredCheck, o ActionsJobObservation) (bool, error) {
	return v.client.LiveRetryCI(run.Repository, c, o)
}

// All live callbacks share this config snapshot and one fresh verifier cache.
func configureLivePass(pass *PassDependencies, db Store, repos map[string]config.Repository, tipsCheckout, serviceCwd string, stderr io.Writer, env *runtimeenv.Environment, factory func(string, string) (watcherHerdr, error)) {
	client := &Client{GitHub: Runner{}, LookupEnv: os.Getenv, Stderr: stderr}
	prompts := PromptBuilder{}
	notifications := runnotify.Notifier{Err: stderr}
	if env != nil {
		client = NewClientWithEnvironment(*env, stderr)
		prompts.Binary = env.Binary
		notifications.GH = gh.WithContext(env.CommandContext(), env.Child()).Run
		notifications.Get = env.Get
	}
	if pass.Fetch == nil {
		pass.Fetch = client
	}
	if pass.Handoffs == nil {
		handoffs := &LiveHandoffs{TipsCheckout: tipsCheckout, ServiceCwd: serviceCwd, Repositories: repos, Prompts: prompts}
		if factory != nil {
			handoffs.NewHerdr = func(session, engine string) (Herdr, error) {
				return factory(session, engine)
			}
		}
		pass.Handoffs = handoffs
	}
	if pass.Notifier == nil {
		pass.Notifier = &LiveNotifier{Store: db, Notifications: notifications}
	}
	if pass.Verifier == nil {
		pass.Verifier = livePassVerifier{BuildLiveVerifier(client, client)}
	}
	if pass.CIRetry == nil {
		pass.CIRetry = liveCI{client}
	}
	if pass.CIRerun == nil {
		pass.CIRerun = liveCI{client}
	}
	if pass.FetchIssueContract == nil {
		pass.FetchIssueContract = client.FetchIssueContract
	}
	pass.CIClient = *client
}
