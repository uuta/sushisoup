package reviewservice

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

type Store interface {
	ResolveRun(context.Context, string, string, int) (store.LauncherRun, error)
	RecordModelCallUsage(store.ModelCallUsage) error
	ReviewRunSnapshot(string) (*store.ReviewRunSnapshot, error)
	ReviewActive() ([]*store.ReviewRunSnapshot, error)
	ReviewCurrent(string) (*store.ReviewExecution, error)
	ReviewSelected(string, *string) (*store.ReviewSelection, error)
	ReviewAdvisoryLock() (bool, error)
	ReviewRecover(string) error
	ReviewLockedRun(string, func(PublishTx, *store.ReviewRunSnapshot) error) error
	ReviewClaim(string, string) (*store.ReviewExecution, error)
	ReviewQueueExpired(string) error
	ReviewTransition(string, string, string, string, store.ReviewTransition) (*store.ReviewExecution, error)
	ReviewEvent(string, string, string) error
	ReviewCallEvent(string, string, string, store.ReviewCall) error
	ReviewRetry(string, string, string, string, string, string) (*store.ReviewExecution, string, error)
	ReviewBlockFailed(string) (string, error)
	ReviewContinue(string) error
	Close()
}
type Dependencies struct {
	runtimeEnvFile     *runtimeenv.FileIdentity
	commandContext     context.Context
	publicationNow     func() time.Time
	binary             *ExecutableIdentity
	ready              func()
	setup              func() (Dependencies, bool)
	LookupEnv          func(string) (string, bool)
	Environment        []string
	Paths              func(string) (string, string, error)
	Home               func() (string, error)
	sakanaHome         func() (string, error)
	Open               func() (Store, store.Identity, error)
	GH                 GitHub
	Config             func(string) ([]config.Repository, error)
	Executable         func() (string, error)
	StatExecutable     func(string) (os.FileInfo, error)
	PollInterval       time.Duration
	Stop               context.Context
	Signals            func() (<-chan os.Signal, func())
	Model              Model
	Git, Codex, Claude string
}
type worker struct {
	db                       Store
	identity                 store.Identity
	tipsCheckout, serviceCwd string
	d                        Dependencies
	stop                     atomic.Bool
	errout                   io.Writer
}

// Command supplies production dependencies explicitly. Tests call Run with
// owned directories and injected DB/GitHub/environment boundaries instead.
func Command(args []string, dir string, load runtimeenv.Loader, out, errout io.Writer) int {
	return SupervisedCommand(args, dir, load, nil, nil, nil, out, errout)
}

func SupervisedCommand(args []string, dir string, load runtimeenv.Loader, stop context.Context, binary *ExecutableIdentity, ready func(), out, errout io.Writer) int {
	configure := runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) Dependencies {
		child := env.Child()
		return Dependencies{Stop: stop, runtimeEnvFile: env.LoadedFile(), commandContext: env.CommandContext(), binary: binary, ready: ready, LookupEnv: env.ChildLookup, Open: func() (Store, store.Identity, error) {
			db, err := store.OpenWithEnvironment(env.CommandContext(), env)
			if err != nil {
				return nil, store.Identity{}, err
			}
			return txStore{db}, db.Identity, nil
		},
			Environment: child, Home: env.Home, sakanaHome: env.SakanaHome, GH: gh.WithContext(env.CommandContext(), child), Git: "git",
			Config: func(path string) ([]config.Repository, error) {
				return config.LoadRepositoriesContext(env.CommandContext(), path, child)
			},
			Signals: func() (<-chan os.Signal, func()) {
				ch := make(chan os.Signal, 1)
				signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
				return ch, func() { signal.Stop(ch) }
			}}

	})
	return Run(args, dir, Dependencies{setup: configure}, out, errout)
}

func Run(args []string, dir string, d Dependencies, out, errout io.Writer) (code int) {
	defer func() {
		if recovered := recover(); recovered != nil {
			fmt.Fprintf(errout, "ERROR: RuntimeError: %v\n", recovered)
			code = 2
		}
	}()
	var err error
	if len(args) == 0 {
		fmt.Fprintln(errout, "usage: sushisoup review-service {serve|status}")
		return 2
	}
	if args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(out, "usage: sushisoup review-service {serve|status}")
		return 0
	}
	command := args[0]
	if command != "serve" && command != "status" {
		fmt.Fprintln(errout, "expected serve or status")
		return 2
	}
	f := flag.NewFlagSet("review-service "+command, flag.ContinueOnError)
	f.SetOutput(errout)
	path, lock, repo, selectedID := "", "", "", ""
	issue := 0
	once := false
	if command == "serve" {
		f.StringVar(&path, "config", "", "")
		f.StringVar(&lock, "lock-file", "", "")
		f.BoolVar(&once, "once", false, "")
	} else {
		f.StringVar(&repo, "repo", "", "")
		f.StringVar(&selectedID, "run", "", "run ID")
		f.Func("issue", "", func(value string) error { var err error; issue, err = launcher.ParseIssueNumber(value); return err })
	}
	if err = f.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	present := map[string]bool{}
	f.Visit(func(v *flag.Flag) { present[v.Name] = true })
	if len(f.Args()) > 0 || command == "status" && store.RunSelection(selectedID, repo, issue) != nil {
		fmt.Fprintln(errout, "required flags are missing or extra arguments were supplied")
		return 2
	}
	if d.setup != nil {
		var ok bool
		if d, ok = d.setup(); !ok {
			return 1
		}
	}
	if d.Model == nil {
		d.Model = &reviewprocess.Runner{}
	}
	var serviceCwd, tipsCheckout, home string
	lockMode := os.FileMode(0755)
	if command == "serve" {
		if d.Paths == nil {
			d.Paths = func(dir string) (string, string, error) {
				return launcher.CheckoutPathsContext(d.cliContext(), dir, d.Environment)
			}
		}
		serviceCwd, tipsCheckout, err = d.Paths(dir)
		if err == nil && (!present["config"] || !present["lock-file"]) {
			home, err = d.Home()
		}
		if err != nil {
			fmt.Fprintln(errout, err)
			return 1
		}
		if !present["lock-file"] {
			lock = pathutil.Join(home, ".local/state/sushisoup/review-service.lock")
			lockMode = 0700
		}
	}
	// Capture before opening the DB: startup work must not hide a replacement.
	binary := d.binary
	if d.StatExecutable == nil {
		d.StatExecutable = os.Stat
	}
	if command == "serve" && !once && binary == nil {
		binary, err = captureExecutable(d.Executable, d.StatExecutable)
		if err != nil {
			fmt.Fprintf(errout, "WARN: review-service: executable identity unavailable; automatic restart disabled: %v\n", err)
		}
	}
	db, id, err := d.Open()
	if err != nil {
		fmt.Fprintf(errout, "review-service: %T\n", err)
		return 1
	}
	defer db.Close()
	w := &worker{db: db, identity: id, tipsCheckout: tipsCheckout, serviceCwd: serviceCwd, d: d, errout: errout}
	fail := func(err error) int { fmt.Fprintf(errout, "ERROR: %s: %s\n", errorCode(err), err); return 2 }
	if command == "status" {
		selected, err := db.ResolveRun(d.cliContext(), selectedID, repo, issue)
		if err != nil {
			return fail(err)
		}
		runID := selected.ID
		run, err := db.ReviewRunSnapshot(runID)
		if err != nil {
			return fail(err)
		}
		backend := run.Metadata.StatusBackend()
		var execution any
		if backend == "noninteractive" {
			current, err := db.ReviewCurrent(runID)
			if err != nil {
				return fail(err)
			}
			if current != nil {
				raw, err := json.Marshal(current)
				if err != nil {
					return fail(err)
				}
				execution, err = pyjson.Decode(raw)
				if err != nil {
					return fail(err)
				}
			}
		}
		raw, err := encoded(pyjson.O("backend", backend, "execution", execution), pyjson.Unicode)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, string(raw))
		return 0
	}
	stop, release := runtimeenv.ServiceStop(d.Stop, d.Signals)
	defer release()
	w.d.Stop = stop

	var uuid [16]byte
	if _, err = rand.Read(uuid[:]); err != nil {
		return fail(err)
	}
	uuid[6] = uuid[6]&15 | 64
	uuid[8] = uuid[8]&63 | 128
	owner := fmt.Sprintf("%x-%x-%x-%x-%x", uuid[:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:])
	if err = os.MkdirAll(pathutil.Parent(lock), lockMode); err != nil {
		return fail(err)
	}
	file, err := os.OpenFile(lock, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		return fail(err)
	}
	defer file.Close()
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassBlockingIOError, err.Error()))
	}
	held, err := db.ReviewAdvisoryLock()
	if err != nil {
		return fail(err)
	}
	if !held {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review service already owns this runner"))
	}
	if err = db.ReviewRecover(owner); err != nil {
		return fail(err)
	}
	warnedStat := false
	for !w.stopping() {
		if binary != nil {
			current, statErr := d.StatExecutable(binary.Path)
			if statErr != nil {
				if !warnedStat {
					fmt.Fprintf(errout, "WARN: review-service: cannot stat executable; will retry: %v\n", statErr)
					warnedStat = true
				}
			} else if !os.SameFile(binary.info, current) {
				if w.stopping() {
					return 0
				}
				fmt.Fprintln(errout, "review-service: new sushisoup binary installed; exiting for restart")
				return 75
			}
		}
		configPath := path
		if !present["config"] {
			configPath, err = launcher.FindConfig(tipsCheckout, home, "", false)
			if err != nil {
				return fail(err)
			}
		}
		repos, err := d.Config(configPath)
		if err != nil {
			return fail(err)
		}
		if w.stopping() {
			break
		}
		if d.ready != nil {
			d.ready()
			d.ready = nil
		}
		if err = w.once(repos, owner); err != nil {
			var transport net.Error
			if w.d.cliContext().Done() != nil && (errors.Is(err, errUnconfirmedReview) || errors.As(err, &transport) && transport.Timeout()) {
				fmt.Fprintln(errout, errUnconfirmedReview)
				return ExitUnconfirmedReview
			}
			return fail(err)
		}
		if once {
			break
		}
		interval := d.PollInterval
		if interval == 0 {
			interval = 2 * time.Second
		}
		timer := time.NewTimer(interval)
		select {
		case <-timer.C:
		case <-stop.Done():
		}
		timer.Stop()
	}
	return 0
}

func (w *worker) stopping() bool {
	return w.stop.Load() || w.d.Stop != nil && w.d.Stop.Err() != nil
}

func (w *worker) verify(repo string, issue int) (bool, error) {
	r := w.d.GH.Run([]string{"issue", "view", strconv.Itoa(issue), "--repo", repo, "--json", "state"})
	if r.Code != 0 {
		// A launch failure can contain Go's "not found" text. Python only
		// interprets absence markers returned by an actual gh invocation.
		if r.Code == 127 && strings.HasPrefix(r.Err, "could not run gh:") {
			return false, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "GitHub issue verification is temporarily unavailable")
		}
		lower := pytext.Lower(r.Err)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "404") || strings.Contains(lower, "could not resolve to") {
			return false, nil
		}
		return false, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "GitHub issue verification is temporarily unavailable")
	}
	if r.Out == "" {
		return false, nil
	}
	value, err := reviewprocess.DecodeJSON([]byte(r.Out))
	if err != nil {
		return false, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "GitHub issue verification returned malformed JSON")
	}
	if value == nil {
		return false, nil
	}
	doc, ok := value.(*pyjson.Object)
	if !ok {
		return false, nil
	}
	return doc.Get("state") == "OPEN", nil
}

// ExitUnconfirmedReview marks a drain with an unconfirmed database write.
const ExitUnconfirmedReview = 3

var errUnconfirmedReview = errors.New("review database outcome unconfirmed; recovery must inspect the durable execution state")

func (w *worker) transition(id, owner, expected, state string, fields store.ReviewTransition) (*store.ReviewExecution, error) {
	job, err := w.db.ReviewTransition(id, owner, expected, state, fields)
	if w.d.cliContext().Done() == nil {
		return job, err
	}
	// PostgreSQL confirmed cancellation of this single statement. Retry on
	// the same advisory-lock session. A lost reply may mean it committed.
	if store.StatementTimedOut(err) {
		job, err = w.db.ReviewTransition(id, owner, expected, state, fields)
	}
	if err != nil {
		return nil, errUnconfirmedReview
	}
	return job, nil
}

func (w *worker) once(repos []config.Repository, owner string) error {
	runs, err := w.db.ReviewActive()
	if err != nil {
		return err
	}
	configured := map[string]config.Repository{}
	for _, repo := range repos {
		if repo.Enabled {
			configured[repo.FullName] = repo
		}
	}
	for _, run := range runs {
		if w.stopping() {
			return nil
		}
		repo := run.Repository
		configuration, enabled := configured[repo]
		if !run.Dispatchable() || !enabled || run.RunnerID != w.identity.Runner || run.MachineID != w.identity.Machine {
			continue
		}
		issue, runID := run.Issue, run.RunID
		job, err := w.db.ReviewCurrent(runID)
		if err != nil {
			return err
		}
		if job == nil {
			continue
		}
		state, outcome := job.State, deref(job.Outcome)
		recovery := run.Status == "reviewing" && (member(state, "failed", "uncertain") && member(outcome, "human_attention", "uncertain_writer", "verification_required") || member(state, "completed", "failed", "obsolete") && member(outcome, "stale", "verification_required"))
		if state != "queued" && state != "publishing" && !recovery {
			continue
		}
		if store.HasWritableTaskIssue(run.SourceRepository) {
			allowed, err := w.verify(repo, issue)
			if err != nil {
				return err
			}
			if !allowed {
				continue
			}
		}
		worktree := pathutil.Join(strings.TrimRight(configuration.WorkspaceRoot, "/")+"/.worktrees", run.WorktreeBasename)
		if state == "publishing" {
			if err = w.finishPublication(runID, worktree, job); err != nil {
				return err
			}
		} else if state == "queued" {
			deadline, err := job.DeadlineAt.Time()
			if err != nil {
				return err
			}
			var claimed *store.ReviewExecution
			if !deadline.After(time.Now()) {
				err = w.db.ReviewQueueExpired(job.ExecutionID)
			} else {
				claimed, err = w.db.ReviewClaim(runID, owner)
			}
			if err != nil {
				return err
			}
			if claimed != nil {
				if err = w.execute(runID, worktree, claimed); err != nil {
					if errors.Is(err, errUnconfirmedReview) {
						return err
					}
					fmt.Fprintf(w.errout, "review %s failed: %s; inspect execution status/logs\n", claimed.ExecutionID, errorCode(err))
				}
			}
		}
		if w.stopping() {
			return nil
		}
		reason, err := w.db.ReviewBlockFailed(runID)
		if err != nil {
			return err
		}
		if reason != "" {
			if !store.HasWritableTaskIssue(run.SourceRepository) {
				continue
			}
			r := w.d.GH.Run([]string{"issue", "comment", strconv.Itoa(issue), "--repo", repo, "--body", BlockedCommentBody(reason, runID)})
			if r.Code != 0 {
				fmt.Fprintf(w.errout, "WARN: blocked comment failed for %s#%d: %s\n", repo, issue, pytext.Strip(r.Err))
			}
		} else if err = w.db.ReviewContinue(runID); err != nil {
			return err
		}
	}
	return nil
}

func BlockedCommentBody(reason, runID string) string {
	return runnotify.BlockedCommentBody(reason, runID)
}

type ExecutableIdentity struct {
	Path string
	info os.FileInfo
}

func CaptureExecutable() (*ExecutableIdentity, error) {
	return captureExecutable(os.Executable, os.Stat)
}

func captureExecutable(executable func() (string, error), stat func(string) (os.FileInfo, error)) (*ExecutableIdentity, error) {
	if executable == nil {
		executable = os.Executable
	}
	path, err := executable()
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	info, err := stat(path)
	if err != nil {
		return nil, err
	}
	return &ExecutableIdentity{Path: path, info: info}, nil
}

func (d Dependencies) cliContext() context.Context {
	if d.commandContext == nil {
		return context.Background()
	}
	return d.commandContext
}
