// Package pmservice executes finite PM jobs without a persistent PM terminal.
package pmservice

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

type Store interface {
	RecordModelCallUsage(store.ModelCallUsage) error
	PMAdvisoryLock() (bool, error)
	PMRuns() ([]*store.PMRun, error)
	PMRunID(string) (*store.PMRun, error)
	PMRecover() error
	PMExpire() error
	PMClaim(string) (*store.PMStep, error)
	PMEffects(string) ([]*store.PMStep, error)
	PMFailures(string) ([]*store.PMStep, error)
	PMRetryBeforeStart(string) (bool, error)
	PMFail(string, string, string, string, bool) error
	PMRejectPRFormat(string, string, string, string, string) error
	PMComplete(string, string, string, json.RawMessage) (*store.PMStep, error)
	PMCompletePlanning(string, string, string, json.RawMessage, store.PlanningCandidates) (*store.PMStep, error)
	PMCheckPlanningOwnership(string, string, string) error
	PMRecordProcess(string, string, string, int, int) error
	PMBeginEffect(string) (*store.PMStep, error)
	PMDefer(string, string) error
	PMBlock(string, string, string, bool, *store.DeliveryReceipt) (bool, error)
	PMFinishHuman(string, string) error
	PMFinishEngineer(string, string, string) (bool, error)
	PMFinishSelection(string, *store.PMStep, *store.EngineerSessionObservation) error
	PMFinishTriage(string, string, string, json.RawMessage) error
	PMFinishPR(string, int) error
	PMRecoverResidualPR(*store.PMRun, *store.PMStep) (*gh.ResidualPR, error)
	PMRecordResidualPR(*store.PMRun, *store.PMStep, int, string) error
	PMResidualIssue(*store.PMRun, *store.PMStep, int, string, string) (*store.ResidualIssue, error)
	PMRewritePlan(*store.PMRun, *store.PMStep) (*store.RewritePlan, error)
	PMReserveRestore(*store.PMRun, *store.PMStep, basesync.RestoreOutcome) error
	PMRecordRewrite(*store.PMRun, *store.PMStep, string, basesync.RestoreOutcome) (*store.PMRun, error)
	ReserveObservation(string, string) (*store.ReservedObservation, error)
	PMRecordTerminal(*store.PMRun, string, *herdr.SessionIdentity, *store.DeliveryReceipt) ([]string, error)
	PMRecordEffectProcess(string, int, int, time.Time) error
	PMCompleteEffectProcess(string) error
	ReadPMRun(string) (*store.PMRun, error)
	CommandCurrentResult(string) (*store.CurrentReviewResult, error)
	ReviewResultDocument(string) (json.RawMessage, error)
	ApplyCurrentResult(string, string, string, func(TriageTx, *store.PMRun, *store.AppliedReviewResult) error, ...store.MeasureReviewGrowth) (*store.AppliedReviewResult, error)
	Close()
}
type Dependencies struct {
	runtimeEnvFile *runtimeenv.FileIdentity
	sakanaHome     func() (string, error)
	commandContext context.Context
	Binary         func() (string, error)
	setup          func() (Dependencies, bool)
	Lookup         func(string) (string, bool)
	Environment    []string
	Paths          func(string) (string, string, error)
	Config         func(string) ([]config.Repository, error)
	Open           func() (Store, error)
	Stop           context.Context
	Signals        func() (<-chan os.Signal, func())
	GH             GitHub
	Herdr          herdr.Transport
	NewHerdr       func(session, engine, cwd string) (Herdr, error)
	Slack          Slack

	// Zero durations retain the production timeouts and polling intervals.
	PRWriterTimeout, TermGrace, KillGrace, PushTimeout time.Duration

	Git   string
	Now   func() time.Time
	UUID  func() (string, error)
	Home  func() (string, error)
	Model Model
}
type worker struct {
	db                              Store
	d                               Dependencies
	tipsCheckout, serviceCwd, owner string
	stop                            atomic.Bool
	errout                          io.Writer
}

func Command(args []string, dir string, load runtimeenv.Loader, out, errout io.Writer) int {
	return SupervisedCommand(args, dir, load, nil, out, errout)
}

func SupervisedCommand(args []string, dir string, load runtimeenv.Loader, stop context.Context, out, errout io.Writer) int {
	configure := runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) Dependencies {
		child := env.Child()
		runner := &reviewprocess.Runner{}
		model := reviewprocess.Func(func(options reviewprocess.Options) (any, error) {
			options.LookupEnv = env.ChildLookup
			if stop != nil {
				options.Cancelled = func() bool { return env.CommandContext().Err() != nil }
			}
			return runner.Run(options)
		})
		return Dependencies{Stop: stop, runtimeEnvFile: env.LoadedFile(), commandContext: env.CommandContext(), Lookup: env.Lookup, Model: model, Binary: env.Binary, UUID: store.UUID, Slack: slack.Func(slack.Post), Home: env.Home, sakanaHome: env.SakanaHome,
			NewHerdr: func(session, engine, cwd string) (Herdr, error) {
				return herdr.NewWithEnvironment(session, engine, env, store.UUID, cwd)
			}, Now: time.Now, Open: func() (Store, error) {
				db, err := store.OpenWithEnvironment(env.CommandContext(), env)
				return txStore{db}, err
			},
			Environment: child, GH: gh.WithContext(env.CommandContext(), child), Git: "git",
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
	var healthPath, stage, lastError string
	var trackHealth bool
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(errout, "ERROR: RuntimeError: %v\n", r)
			code = 2
			stage, lastError = "panic", string(reviewprotocol.ClassRuntimeError)
		}
		if trackHealth {
			updateHealth(healthPath, code, stage+"/"+lastError, d, errout)
		}
	}()
	var err error
	flags := flag.NewFlagSet("pm-step-service", flag.ContinueOnError)
	flags.SetOutput(errout)
	var path, lock string
	var once bool
	flags.StringVar(&path, "config", "", "")
	flags.StringVar(&lock, "lock-file", "", "")
	flags.BoolVar(&once, "once", false, "")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "usage: sushisoup pm-step-service [--config PATH] [--lock-file PATH] [--once]")
	}
	for _, arg := range args {
		if arg == "--help" || arg == "-h" {
			flags.SetOutput(out)
		}
	}
	if err = flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	present := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { present[f.Name] = true })
	if len(flags.Args()) > 0 {
		fmt.Fprintln(errout, "usage: sushisoup pm-step-service [--config PATH] [--lock-file PATH] [--once]")
		return 2
	}
	if d.setup != nil {
		var ok bool
		if d, ok = d.setup(); !ok {
			return 1
		}
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Model == nil {
		d.Model = &reviewprocess.Runner{}
	}
	if d.Slack == nil {
		d.Slack = slack.Func(slack.Post)
	}
	if d.NewHerdr == nil {
		d.NewHerdr = func(session, engine, cwd string) (Herdr, error) {
			return herdr.New(session, engine, d.Lookup, d.Herdr, d.UUID, cwd)
		}
	}
	if d.Paths == nil {
		d.Paths = func(dir string) (string, string, error) {
			return launcher.CheckoutPathsContext(d.cliContext(), dir, d.Environment)
		}
	}
	serviceCwd, tipsCheckout, err := d.Paths(dir)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	var home string
	if !present["config"] || !present["lock-file"] {
		home, err = d.Home()
		if err != nil {
			fmt.Fprintln(errout, err)
			return 1
		}
	}
	if !present["lock-file"] {
		lock = pathutil.Join(home, ".local/state/sushisoup/pm-step-service.lock")
		if err = os.MkdirAll(filepath.Dir(lock), 0700); err != nil {
			fmt.Fprintln(errout, err)
			return 1
		}
	}
	healthPath, trackHealth, stage = lock+".health.json", true, "config"
	var repos []config.Repository
	if !present["config"] {
		path, err = launcher.FindConfig(tipsCheckout, home, "", false)
	}
	if err == nil {
		repos, err = d.Config(path)
	}
	if err != nil {
		lastError = class(err)
		fmt.Fprintf(errout, "ERROR: %s: %s\n", class(err), err)
		return 1
	}
	stage = "db_open"
	db, err := d.Open()
	if err != nil {
		lastError = fmt.Sprintf("%T", err)
		fmt.Fprintf(errout, "pm-step-service: %T\n", err)
		return 1
	}
	defer db.Close()
	fail := func(err error) int {
		lastError = class(err)
		if lastError == string(reviewprotocol.ClassBlockingIOError) {
			trackHealth = false
		}
		fmt.Fprintf(errout, "ERROR: %s: %s\n", class(err), err)
		return 2
	}
	stage = "identity"
	owner, err := d.UUID()
	if err != nil {
		return fail(err)
	}
	w := &worker{db: db, d: d, tipsCheckout: tipsCheckout, serviceCwd: serviceCwd, owner: owner, errout: errout}
	stop, release := runtimeenv.ServiceStop(d.Stop, d.Signals)
	defer release()
	w.d.Stop = stop

	stage = "lock_dir"
	if err = os.MkdirAll(filepath.Dir(lock), 0755); err != nil {
		return fail(err)
	}
	file, err := os.OpenFile(lock, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0666)
	if err != nil {
		return fail(err)
	}
	defer file.Close()
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(&reviewprotocol.Error{Class: string(reviewprotocol.ClassBlockingIOError), Message: err.Error()})
	}
	stage = "advisory_lock"
	held, err := db.PMAdvisoryLock()
	if err != nil {
		return fail(err)
	}
	if !held {
		trackHealth = false
		return fail(runtimeError("finite PM step service already owns this runner"))
	}
	stage = "recover"
	if err = db.PMRecover(); err != nil {
		return fail(err)
	}
	stage = "pass"
	for !w.stopping() {
		worked, err := w.pass(repos)
		if err != nil {
			return fail(err)
		}
		if once {
			return 0
		}
		if !worked {
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-timer.C:
			case <-stop.Done():
			}
			timer.Stop()
		}
	}
	return 0
}
func object(v any) *pyjson.Object              { return pmprotocol.Object(v) }
func text(o *pyjson.Object, key string) string { return pmprotocol.Text(o, key) }
func protocolDocument(raw json.RawMessage) *pyjson.Object {
	value, err := pyjson.Decode(raw)
	if err != nil && len(raw) != 0 {
		panic(err)
	}
	return object(value)
}
func class(err error) string {
	var postgres *pgconn.PgError
	if errors.As(err, &postgres) {
		if name := postgresClasses[postgres.Code]; name != "" {
			return name
		}
	}

	var e *reviewprotocol.Error
	if errors.As(err, &e) {
		if e.Class != "" {
			return e.Class
		}
		return string(reviewprotocol.ClassReviewExecutionError)
	}
	var h *herdr.Error
	if errors.As(err, &h) {
		return h.Class
	}
	if errors.Is(err, os.ErrNotExist) {
		return string(reviewprotocol.ClassFileNotFoundError)
	}
	if errors.Is(err, os.ErrPermission) {
		return string(reviewprotocol.ClassPermissionError)
	}
	if errors.Is(err, syscall.EISDIR) {
		return string(reviewprotocol.ClassIsADirectoryError)
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return string(reviewprotocol.ClassNotADirectoryError)
	}
	if errors.Is(err, os.ErrExist) {
		return string(reviewprotocol.ClassFileExistsError)
	}
	return string(reviewprotocol.ClassRuntimeError)
}
func errorCode(err error) string {
	var e *reviewprotocol.Error
	if errors.As(err, &e) && e.Code != "" {
		return e.Code
	}
	var h *herdr.Error
	if errors.As(err, &h) {
		return h.Code
	}
	var p *prNotAttempted
	if errors.As(err, &p) {
		return p.Code
	}
	return class(err)
}
func runtimeError(message string) error {
	return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, message)
}
func guarded(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = runtimeError(fmt.Sprint(r))
		}
	}()
	return fn()
}
func worktree(repo config.Repository, run *store.PMRun) string {
	return pathutil.Join(strings.TrimRight(repo.WorkspaceRoot, "/")+"/.worktrees", run.WorktreeBasename)
}
func (w *worker) stopping() bool {
	return w.stop.Load() || w.d.Stop != nil && w.d.Stop.Err() != nil
}

func (w *worker) pass(repos []config.Repository) (bool, error) {
	configs := map[string]config.Repository{}
	for _, r := range repos {
		if r.Enabled {
			configs[r.FullName] = r
		}
	}
	if err := w.db.PMExpire(); err != nil {
		return false, err
	}
	coordinates, err := w.db.PMRuns()
	if err != nil {
		return false, err
	}
	runs := []*store.PMRun{}
	for _, row := range coordinates {
		if _, ok := configs[row.Repository]; ok {
			run, e := w.db.ReadPMRun(row.RunID)
			if e != nil {
				return false, e
			}
			runs = append(runs, run)
		}
	}
	for _, run := range runs {
		if w.stopping() {
			return false, nil
		}
		repo := run.Repository
		issue := run.Issue
		cfg := configs[repo]
		if status := run.Status; status == "reviewing" || status == "fixing" || status == "blocked" {
			if err := guarded(func() error { return w.enqueueReview(cfg, run) }); err != nil {
				fmt.Fprintf(w.errout, "finite PM review enqueue failed for %s#%d: %s; durable review state remains authoritative\n", repo, issue, class(err))
				continue
			}
		}
		failures, e := w.db.PMFailures(run.RunID)
		if e != nil {
			return false, e
		}
		for _, failure := range failures {
			handled, err := w.db.PMRetryBeforeStart(failure.ID)
			if err != nil || handled {
				return true, err
			}
			code := failure.ErrorCode
			if code == "" {
				code = "unknown_failure"
			}
			reason := fmt.Sprintf("Finite PM step %.12s (%s) pm %s stopped without a usable result: %s. If a writer process may still be alive, confirm it stopped before authorizing another execution.", failure.ID, failure.Kind, strings.Join(failure.Policy(), "/"), code)
			if strings.HasSuffix(failure.DedupeKey, ":retry") {
				reason += " Automatic retry already made; inspect the earlier attempt before authorizing another execution."
			}
			_, e = w.db.PMBlock(failure.ID, reason, code, true, nil)
			return true, e
		}
		effects, e := w.db.PMEffects(run.RunID)
		if e != nil {
			return false, e
		}
		for _, effect := range effects {
			latest, e := w.db.ReadPMRun(run.RunID)
			if e != nil {
				return false, e
			}
			applied := false
			e = guarded(func() error {
				var err error
				applied, err = w.apply(cfg, latest, effect)
				if err != nil {
					return err
				}
				if applied && (effect.Kind == "planning" || effect.Kind == "fix_handoff") {
					updated, err := w.db.ReadPMRun(run.RunID)
					if err != nil {
						return err
					}
					blocker := updated.Metadata.Delivery.InspectionBlocker
					if blocker != "" && updated.Status == "blocked" {
						w.notify(latest, blocker)
					}
				}
				return nil
			})
			if e == nil {
				continue
			}
			id := effect.ID
			kind := effect.Kind
			var delivery *herdr.Error
			var preparation *prNotAttempted
			if errors.As(e, &delivery) && delivery.NotAttempted() {
				if kind != "planning" && kind != "fix_handoff" {
					return false, e
				}
				if delivery.IsClass(herdr.ClassLegacyIdentity, herdr.ClassMissingAgent, herdr.ClassReplacedAgent) {

					action := "Finish or cancel the legacy Engineer run manually; do not adopt it."
					if !delivery.IsClass(herdr.ClassLegacyIdentity) {
						action = "Inspect the stored Herdr identity " + pyjson.Repr(protocolDocument(latest.Binding.AuditIdentity())) + " and live dedicated session; do not restart, adopt or prompt a replacement."
					}
					reason := fmt.Sprintf("Engineer delivery stopped (%s): %s. %s", delivery.Code, delivery, action)
					evidence, err := herdr.DeliveryEvidence(delivery.Evidence)
					if err != nil {
						return false, err
					}
					receipt := &store.DeliveryReceipt{StepID: id, State: "not_attempted", Error: delivery.Code, Reason: delivery.Error(), Delivery: evidence, FallbackIdentity: latest.Binding.AuditIdentity()}
					blocked, err := w.db.PMBlock(id, reason, delivery.Code, false, receipt)
					if err != nil {
						return false, err
					}
					if blocked {
						w.notify(latest, reason)
					}
					return true, nil
				}
				if err := w.db.PMDefer(id, effect.Generation); err != nil {
					return false, err
				}
				fmt.Fprintf(w.errout, "finite engineer delivery deferred for %s#%d; nothing was sent; retry in 60 seconds: %s\n", repo, issue, delivery)
				continue
			}
			if errors.As(e, &preparation) {
				if kind != "pr_preparation" {
					return false, e
				}
				_, err := w.db.PMBlock(id, fmt.Sprintf("PR creation was not attempted (%s): %s.", preparation.Code, preparation), preparation.Code, false, nil)
				return true, err
			}
			code := errorCode(e)
			reason := fmt.Sprintf("Finite PM step %.12s could not prove its %s effect completed (%s); inspect external reality before retrying.", id, kind, code)
			_, err := w.db.PMBlock(id, reason, "effect_"+code, true, nil)
			return true, err
		}
	}
	job, err := w.db.PMClaim(w.owner)
	if err != nil || job == nil {
		return false, err
	}
	id, generation := job.ID, job.Generation
	if w.stopping() {
		return true, w.db.PMFail(id, w.owner, generation, string(reviewprotocol.CodeServiceShutdownBeforeStart), false)
	}
	row, err := w.db.PMRunID(job.RunID)
	if err != nil {
		return false, err
	}
	if row == nil {
		return true, w.db.PMFail(id, w.owner, generation, "run_not_configured", false)
	}
	cfg, ok := configs[row.Repository]
	if !ok {
		return true, w.db.PMFail(id, w.owner, generation, "run_not_configured", false)
	}
	if err = guarded(func() error { return w.execute(job, worktree(cfg, row)) }); err != nil {
		fmt.Fprintf(w.errout, "finite PM step %s failed: %s; inspect durable execution state\n", id, class(err))
	}
	return true, nil
}
func (w *worker) execute(job *store.PMStep, wt string) (err error) {
	id, generation, kind := job.ID, job.Generation, job.Kind
	deadline, e := job.Deadline.Time()
	if e != nil {
		return e
	}
	now := w.d.Now()
	remaining := deadline.Sub(now)
	if remaining <= 0 {
		if e = w.db.PMFail(id, w.owner, generation, string(reviewprotocol.CodeDeadlineExceededBeforeStart), false); e != nil {
			return e
		}
		return &reviewprotocol.Error{Code: string(reviewprotocol.CodeDeadlineExceededBeforeStart)}
	}
	err = guarded(func() error {
		input := protocolDocument(job.Input)
		var value any
		var candidates store.PlanningCandidates
		var e error
		challenger := pmprotocol.ChallengerPolicy(kind, input, job.Policy)
		switch {
		case kind == "triage":
			value, e = pmprotocol.Triage(input)
		case challenger != nil:
			value, candidates, e = w.runPlanningCompetition(job, wt, time.Now().Add(remaining), input, challenger)
		default:
			value, e = w.runModel(job, wt, remaining)
		}
		if e != nil {
			return e
		}
		raw, e := pyjson.Encode(value, pyjson.Unicode)
		if e != nil {
			return e
		}
		var completed *store.PMStep
		if challenger != nil {
			completed, e = w.db.PMCompletePlanning(id, w.owner, generation, raw, candidates)
		} else {
			completed, e = w.db.PMComplete(id, w.owner, generation, raw)
		}
		if e != nil {
			return e
		}
		if completed == nil {
			return &reviewprotocol.Error{Code: string(reviewprotocol.CodeExecutionOwnershipChanged), Uncertain: true}
		}
		return nil
	})
	if err != nil {
		var execution *reviewprotocol.Error
		code := class(err)
		uncertain := false
		if errors.As(err, &execution) && execution.Code != "" {
			code = execution.Code
			uncertain = execution.Uncertain
		}
		if kind == "pr_preparation" && !uncertain && code == string(reviewprotocol.CodeInvalidFinalResult) {
			e = w.db.PMRejectPRFormat(id, w.owner, generation, job.PRFormatRequest, execution.Message)
		} else {
			e = w.db.PMFail(id, w.owner, generation, code, uncertain)
		}
		if e != nil {
			return e
		}
	}
	return err
}
func (w *worker) runModel(job *store.PMStep, wt string, remaining time.Duration) (any, error) {
	input := protocolDocument(job.Input)
	if receipt := protocolDocument(job.Result); job.Kind == "pr_preparation" && text(receipt, "pr_format_reason") != "" {
		head, err := gittext.CheckedHeadContext(w.d.cliContext(), w.d.Git, w.d.Environment, wt)
		if err != nil || head != text(input, "head_sha") || job.PRFormatRequest == "" || text(receipt, "review_request") != job.PRFormatRequest {
			return nil, &reviewprotocol.Error{Code: string(reviewprotocol.CodeRequestOrHeadChanged)}
		}
	}
	return w.runModelCall(job, wt, time.Now().Add(remaining), job.Kind, job.Kind, input, job.Policy(), "")
}

func (w *worker) runModelCall(job *store.PMStep, wt string, deadline time.Time, kind, name string, input *pyjson.Object, policy []string, correction string) (result any, err error) {
	id, generation := job.ID, job.Generation
	competition := kind == pmprotocol.PlanningCandidate || kind == pmprotocol.PlanningSynthesis
	root := pathutil.Join(wt, "tmp", "pm-step-executions")
	schemaPath := pathutil.Join(root, id+".schema.json")
	if e := os.MkdirAll(root, 0755); e != nil {
		return nil, e
	}
	schema, e := pmprotocol.Schema(kind, input)
	if e != nil {
		return nil, e
	}
	raw, e := pyjson.Encode(schema, pyjson.ASCII)
	if e != nil {
		return nil, e
	}
	if e = os.WriteFile(schemaPath, raw, 0666); e != nil {
		return nil, e
	}
	argv, e := reviewprocess.CLIArgv(policy[0], policy[1], policy[2], schemaPath)
	if e != nil {
		return nil, e
	}
	prompt, e := pmprotocol.Prompt(kind, input)
	if e != nil {
		return nil, e
	}
	if reason := text(protocolDocument(job.Result), "pr_format_reason"); kind == "pr_preparation" && reason != "" {
		prompt += "\n\nThe previous PR preparation result was rejected. Correct this rule and return a new result: " + reason
	}
	if correction != "" {
		prompt += "\n\nThe previous planning synthesis was rejected. Correct this rule and return a new result: " + correction
	}
	prompt, e = reviewprocess.ProviderPrompt(w.tipsCheckout, prompt, policy[0], schemaPath)
	if e != nil {
		return nil, e
	}
	attempt := 1
	// Synthesis counts its own invocations within this execution.
	if correction != "" || kind != pmprotocol.PlanningSynthesis && strings.HasSuffix(job.DedupeKey, ":retry") {
		attempt = 2
	}
	var usage *reviewprocess.Usage
	observed := time.Time{}
	defer func() {
		if usage == nil {
			if competition && err == nil {
				err = runtimeError("planning competition model usage missing")
			}
			return
		}
		outcome := "completed"
		if err != nil {
			outcome = "failed"
		}
		if saveErr := w.db.RecordModelCallUsage(store.ModelCallUsage{Source: "pm", ExecutionID: id, CallName: name, Attempt: attempt, Engine: policy[0], Model: policy[1], Effort: policy[2], Outcome: outcome, ObservedAt: observed, Usage: *usage}); saveErr != nil {
			if competition && err == nil {
				err = runtimeError("planning competition model usage could not be saved")
			}
			fmt.Fprintf(w.errout, "WARN: model usage save: %T\n", saveErr)
		}
	}()
	started := func(pid, pgid int) error {
		if name == pmprotocol.PlanningChallenger || name == pmprotocol.PlanningSynthesis {
			return w.db.PMCheckPlanningOwnership(id, w.owner, generation)
		}
		return w.db.PMRecordProcess(id, w.owner, generation, pid, pgid)
	}
	var rejection error
	result, err = w.d.Model.Run(reviewprocess.Options{
		Argv: argv, Prompt: prompt, Engine: policy[0], Worktree: wt,
		LogDir: pathutil.Join(root, id), ServiceDir: w.serviceCwd, Deadline: deadline,
		LookupEnv: w.d.Lookup, SakanaHome: w.d.sakanaHome, RuntimeEnvFile: w.d.runtimeEnvFile,
		PlanningCompetition: competition, OnStarted: started,
		OnUsage: func(u reviewprocess.Usage) { usage = &u; observed = time.Now() },
		Validate: func(value any) error {
			_, rejection = pmprotocol.Validate(kind, value, input)
			return rejection
		},
	})
	var reason string
	switch kind {
	case "pr_preparation":
		reason = "PR preparation must return one valid JSON result matching the schema"
	case pmprotocol.PlanningSynthesis:
		reason = "planning synthesis must return one valid JSON result matching the schema"
	}
	if reason == "" || reviewprotocol.IsUncertain(err) || errorCode(err) != string(reviewprotocol.CodeInvalidFinalResult) {
		return result, err
	}
	if rejection != nil {
		reason = rejection.Error()
	}
	if kind == pmprotocol.PlanningSynthesis {
		fmt.Fprintf(w.errout, "finite PM step %s planning synthesis attempt %d rejected: %s\n", id, attempt, reason)
	}
	return nil, &reviewprotocol.Error{Code: string(reviewprotocol.CodeInvalidFinalResult), Message: reason}
}

func (w *worker) notify(run *store.PMRun, reason string) {
	current, err := w.db.ReadPMRun(run.RunID)
	if err != nil {
		fmt.Fprintf(w.errout, "WARN: Engineer blocker context unavailable: %s\n", class(err))
		return
	}
	if current.Status != "blocked" || (current.BlockReason == nil || *current.BlockReason != reason) || current.Metadata.Generation != run.Metadata.Generation {
		return
	}
	var github func([]string) gh.Result
	if w.d.GH != nil {
		github = w.d.GH.Run
	}
	n := runnotify.Notifier{GH: github, Err: w.errout}
	if err = guarded(func() error {
		return n.CommentBlocked(current.Repository, current.Issue, current.RunID, current.BlockReason, current.TaskSource)
	}); err != nil {
		fmt.Fprintf(w.errout, "WARN: Engineer blocker notification failed: %s\n", class(err))
	}
}
func (w *worker) enqueueReview(cfg config.Repository, run *store.PMRun) error {
	repo := run.Repository
	current, err := w.db.CommandCurrentResult(run.RunID)
	if err != nil || current == nil || current.State != "completed" {
		return err
	}
	id := current.ExecutionID
	head := current.HeadSHA
	if current.AppliedAt == nil {
		head, err = gittext.CheckedHeadContext(w.d.cliContext(), w.d.Git, w.d.Environment, worktree(cfg, run))
		if err != nil {
			return err
		}
	}
	raw, err := w.db.ReviewResultDocument(id)
	if err != nil {
		return err
	}
	document := protocolDocument(raw)
	input := pyjson.O("repository", repo, "issue", run.Issue, "review_execution_id", id, "review_generation", current.Generation, "head_sha", current.HeadSHA, "source_review_status", document.Get("status"), "review_summary", document.Get("summary"), "blocker_kind", document.Get("blocker_kind"), "must_fix", document.Get("must_fix"), "verification", document.Get("verification"))
	if !run.HasWritableIssue() {
		input.Delete("issue")
		input.Set("run_id", run.RunID)
		input.Set("issue_title", run.ApprovedTask.Title)
		input.Set("issue_contract", run.ApprovedTask.Body)
		input.Set("task_instructions", run.TaskSource.ExternalTaskInstructions(run.RunID))
	}
	if value, ok := document.Lookup("unverifiable_external"); ok {
		input.Set("unverifiable_external", value)
	}
	if current.CandidateID != nil {
		evidence := protocolDocument(current.SubmissionEvidence)
		if len(evidence.Fields) == 0 {
			return runtimeError("current candidate review is missing its submission evidence")
		}
		input.Set("candidate_submission_id", *current.CandidateID)
		input.Set("submission_evidence", evidence)
	}
	_, err = w.db.ApplyCurrentResult(run.RunID, id, head, func(tx TriageTx, locked *store.PMRun, applied *store.AppliedReviewResult) error {
		next := applied.NextStep
		input.Set("next_step", next)
		input.Set("review_status", pmprotocol.AppliedReviewStatus(next, applied.Status))
		raw, e := pyjson.EncodeEvidence(input, pyjson.Unicode)
		if e != nil {
			return e
		}
		return tx.PMEnqueueReviewTriage(locked, id, raw)
	}, func(first, head string, locations []string) (gittext.RepairGrowth, error) {
		return gittext.MeasureRepairGrowth(w.d.cliContext(), w.d.Git, w.d.Environment, worktree(cfg, run), first, head, locations)
	})
	return err
}

func (d Dependencies) cliContext() context.Context {
	if d.commandContext == nil {
		return context.Background()
	}
	return d.commandContext
}
