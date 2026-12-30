// Package agentrun implements the finite agent and owner command boundaries.
package agentrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/term"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyuuid"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

type Dependencies struct {
	setup              func() (Dependencies, bool)
	Input              io.Reader
	Terminals          func() (stdin, stdout bool)
	SelectModelSetting func(ModelSettingsPrompt) (int, error)
	ModelList          modelListFetch
	ModelListWait      func(time.Duration)
	sakanaHome         func() (string, error)
	Get                func(string) string
	Environment        []string
	Open               func(bool) (Store, error)
	GH                 GitHub
	DirectGH           DirectGitHub
	Git                string
	Slack              Slack

	// Zero durations retain the production timeouts and polling intervals.
	PendingHandoffTimeout, PendingHandoffPollInterval time.Duration

	Home func() (string, error)
}

func Command(name string, args []string, dir string, load runtimeenv.Loader, out, errout io.Writer) int {
	configure := runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) Dependencies {

		child := env.Child()
		return Dependencies{Get: env.Get, Environment: child, Open: func(owner bool) (Store, error) {
			if owner {
				db, err := store.OpenOwner(env.Get)
				return txStore{db}, err
			}
			db, err := store.OpenWithLookup(context.Background(), env.Get)
			return txStore{db}, err
		}, GH: gh.WithEnvironment(child), Slack: slack.Func(slack.Post), DirectGH: DirectFunc(func(args []string) (gh.Result, error) {
			return runDirectGH("gh", gh.Timeout, args, child)
		}), Git: "git", Home: env.Home, sakanaHome: env.SakanaHome}

	})
	return Run(name, args, dir, Dependencies{setup: configure, Input: os.Stdin, Terminals: func() (bool, bool) {
		stdout, ok := out.(interface{ Fd() uintptr })
		return term.IsTerminal(os.Stdin.Fd()), ok && term.IsTerminal(stdout.Fd())
	}}, out, errout)
}

func runDirectGH(program string, timeout time.Duration, args []string, environment ...[]string) (gh.Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var child []string
	if len(environment) != 0 {
		child = environment[0]
	}
	cmd := runtimeenv.Command(ctx, child, program, args...)
	cmd.WaitDelay = gh.WaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	r := gh.Result{Out: stdout.String(), Err: stderr.String()}
	if err != nil {
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return r, reviewprotocol.NewError(reviewprotocol.ClassTimeoutError, fmt.Sprintf("gh timed out after %s: gh %s", timeout, strings.Join(args, " ")))
		case errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil:
			r.Code = cmd.ProcessState.ExitCode()
		case errors.As(err, &exit):
			r.Code = exit.ExitCode()
		default:
			return r, reviewprotocol.NewError(reviewprotocol.ClassFileNotFoundError, err.Error())
		}
	}
	if !utf8.ValidString(r.Out) || !utf8.ValidString(r.Err) {
		return r, reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "gh output is not UTF-8")
	}
	return r, nil
}

func class(err error) string {
	var typed *reviewprotocol.Error
	if errors.As(err, &typed) {
		return typed.Class
	}
	return fmt.Sprintf("%T", err)
}
func obj(v any) *pyjson.Object {
	if o, ok := v.(*pyjson.Object); ok && o != nil {
		return o
	}
	return pyjson.O()
}
func str(v any) string { return pyjson.Str(v) }
func num(v any) int    { var n int; fmt.Sscan(str(v), &n); return n }
func includes(v string, choices ...string) bool {
	for _, c := range choices {
		if v == c {
			return true
		}
	}
	return false
}

type options struct {
	values      map[string]string
	refs        []string
	positionals []string
	help        bool
}

func parse(args []string, required, optional []string, positional bool) (options, error) {
	o := options{values: map[string]string{}}
	allowed := append(append([]string{}, required...), optional...)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--help" || a == "-h" {
			o.help = true
			return o, nil
		}
		if !strings.HasPrefix(a, "--") {
			if positional && (!strings.HasPrefix(a, "-") || valueToken(a)) {
				o.positionals = append(o.positionals, a)
				continue
			}
			return o, fmt.Errorf("unrecognized argument %s", a)
		}
		key, value, equal := strings.Cut(a[2:], "=")
		if !includes(key, allowed...) {
			return o, fmt.Errorf("unrecognized option --%s", key)
		}
		if key == "json" || key == "reset-fix-rounds" {
			if key == "json" && positional && len(o.positionals) == 0 {
				return o, fmt.Errorf("unrecognized option --json before subcommand")
			}
			if equal {
				return o, fmt.Errorf("--%s takes no value", key)
			}
			o.values[key] = "true"
			continue
		}
		if !equal {
			i++
			if i == len(args) || !valueToken(args[i]) {
				return o, fmt.Errorf("--%s: expected one argument", key)
			}
			value = args[i]
		}
		// argparse validates each occurrence before applying last-value-wins.
		switch key {
		case "issue", "pr":
			if _, err := launcher.ParseIssueNumber(value); err != nil {
				return o, err
			}
		case "result-kind":
			if !includes(value, "candidate", "blocked", "failure", "uncertainty") {
				return o, store.EngineerMalformed("result kind must be candidate, blocked, failure, or uncertainty")
			}
		case "classification":
			if !includes(value, "valid_must_fix", "retryable_external", "obsolete", "needs_user_judgment") {
				return o, fmt.Errorf("invalid choice for classification")
			}
		}
		o.values[key] = value
		if key == "evidence-ref" {
			o.refs = append(o.refs, value)
		}
	}
	for _, key := range required {
		if _, ok := o.values[key]; !ok {
			return o, fmt.Errorf("--%s is required", key)
		}
	}
	return o, nil
}
func valueToken(s string) bool {
	if !strings.HasPrefix(s, "-") || s == "-" || strings.Contains(s, " ") {
		return true
	}
	s = s[1:]
	s = strings.TrimPrefix(s, ".")
	return len(s) > 0 && s[0] >= '0' && s[0] <= '9'
}
func Run(name string, args []string, dir string, d Dependencies, out, errout io.Writer) (code int) {
	defer func() {
		if recover() != nil {
			if name == "engineer-result" {
				fmt.Fprintln(errout, "ERROR: Engineer result NOT recorded: RuntimeError")
				code = 2
			} else if name == "model-settings" {
				fmt.Fprintln(errout, "Model settings command failed: RuntimeError")
				code = 1
			} else {
				fmt.Fprintln(errout, "RuntimeError: command failed")
				code = 1
			}
		}
	}()
	required, optional := []string{}, []string{}
	switch name {
	case "engineer-result":
		required = []string{"step", "generation", "base-sha", "head-sha", "result-kind", "verification-evidence"}
		optional = []string{"summary", "observation"}
	case "mark-pr-open":
		required = []string{"pr"}
		optional = []string{"worktree"}
	case "resume":
		optional = []string{"reset-fix-rounds", "reason"}
	case "cancel":
		required = []string{"run", "reason"}
	case "mark-blocked":
		required = []string{"reason"}
	case "record-ci-failure-classification":
		required = []string{"failure-key", "classification", "summary", "evidence-ref"}
		optional = []string{"user-action"}
	case "model-settings":
		optional = []string{"json"}
	case "provision-labels":
		optional = []string{"config"}
	default:
		return 2
	}
	selectsRun := name != "model-settings" && name != "provision-labels" && name != "cancel"
	if selectsRun {
		optional = append(optional, "run", "repo", "issue")
	}
	o, err := parse(args, required, optional, name == "model-settings" || name == "resume")
	synopsis := name
	if name == "resume" {
		synopsis += " <owner/repo>#<issue> [--reset-fix-rounds] [--reason <text>]"
	} else if name == "cancel" {
		synopsis += " --run <id> --reason <text>"
	}
	usage := func(e error) int {
		fmt.Fprintf(errout, "usage: sushisoup %s\nsushisoup %s: error: %s\n", synopsis, name, e)
		return 2
	}
	switch {
	case reviewprotocol.IsClass(err, reviewprotocol.ClassEngineerReportMalformed):
		return malformedEngineerResult(err, errout)
	case err != nil:
		return usage(err)
	}
	if o.help {
		fmt.Fprintf(out, "usage: sushisoup %s\n", synopsis)
		return 0
	}
	v := o.values
	if name == "cancel" {
		if v["run"], err = pyuuid.Parse(v["run"]); err != nil {
			return usage(fmt.Errorf("--run must be a UUID"))
		}
		if strip(v["reason"]) == "" {
			return usage(fmt.Errorf("--reason must be non-empty"))
		}
	}
	issue, pr := 0, 0
	for _, key := range []string{"issue", "pr"} {
		if s, ok := v[key]; ok {
			n, e := launcher.ParseIssueNumber(s)
			if e != nil {
				return usage(e)
			}
			if key == "issue" {
				issue = n
			} else {
				pr = n
			}
		}
	}
	interactiveModels := false
	if name == "model-settings" && len(o.positionals) == 0 && d.Terminals != nil {
		stdin, stdout := d.Terminals()
		interactiveModels = stdin && stdout
	}
	if name == "model-settings" && !interactiveModels {
		if err = validateModel(o); err != nil {
			return usage(err)
		}
	}
	if name == "resume" {
		if err = validateResume(&o); err != nil {
			return usage(err)
		}
		issue, _ = launcher.ParseIssueNumber(v["issue"])
	}
	if selectsRun {
		if err = store.RunSelection(v["run"], v["repo"], issue); err != nil {
			return usage(err)
		}
	}
	if name == "mark-blocked" && strip(v["reason"]) == "" {
		fmt.Fprintln(errout, "ERROR: --reason must be a non-empty, specific blocker")
		return 2
	}
	fail := func(e error) int {
		if name == "engineer-result" {
			fmt.Fprintf(errout, "ERROR: Engineer result NOT recorded: %s\n", class(e))
			return 2
		}
		if name == "model-settings" {
			fmt.Fprintf(errout, "Model settings command failed: %s\n", class(e))
			return 1
		}
		var typed *reviewprotocol.Error
		if errors.As(e, &typed) {
			fmt.Fprintf(errout, "%s: %s\n", typed.Class, typed.Message)
		} else {
			fmt.Fprintf(errout, "%T\n", e)
		}
		return 1
	}
	var report store.EngineerReport
	if name == "engineer-result" {
		dir, err = engineerWorktree(dir)
		if err != nil {
			fmt.Fprintf(errout, "ERROR: Engineer result NOT recorded: %s\n", class(err))
			return 2
		}
		report, err = parseEngineerReport(o, issue)
		if err != nil {
			if reviewprotocol.IsClass(err, reviewprotocol.ClassEngineerReportMalformed) {
				return malformedEngineerResult(err, errout)
			}
			fmt.Fprintf(errout, "ERROR: Engineer result NOT recorded: %s\n", err)
			return 2
		}
	}
	if d.setup != nil {
		production, ok := d.setup()
		if !ok {
			return 1
		}
		production.Input, production.Terminals = d.Input, d.Terminals
		d = production
	}
	if d.Slack == nil {
		d.Slack = slack.Func(slack.Post)
	}
	if d.PendingHandoffTimeout == 0 {
		d.PendingHandoffTimeout = 30 * time.Second
	}
	if d.PendingHandoffPollInterval == 0 {
		d.PendingHandoffPollInterval = 500 * time.Millisecond
	}
	if name == "provision-labels" {
		return provision(o, dir, d, errout, fail)
	}
	if report.Head == store.CurrentEngineerHead {
		report.Head, err = gittext.Head(d.Git, d.Environment, dir)
		if err != nil {
			return fail(err)
		}
		if err = store.ValidateEngineerHead(report.Head); err != nil {
			return fail(err)
		}
	}
	db, err := d.Open(name == "model-settings" || name == "resume" || name == "cancel")
	if err != nil {
		return fail(err)
	}
	defer db.Close()
	if selectsRun {
		selected, e := db.ResolveRun(context.Background(), v["run"], v["repo"], issue)
		if e != nil {
			if name == "engineer-result" && reviewprotocol.IsClass(e, reviewprotocol.ClassValueError) {
				fmt.Fprintln(errout, e)
			}
			return fail(e)
		}
		v["run"], v["repo"], issue = selected.ID, selected.Repo, selected.Issue
		report.RunID, report.Repo, report.Issue = selected.ID, selected.Repo, selected.Issue
	}
	var github func([]string) gh.Result
	if d.GH != nil {
		github = d.GH.Run
	}
	n := runnotify.Notifier{GH: github, Err: errout}
	switch name {
	case "resume":
		return resume(db, o, issue, d, out, errout, fail)
	case "cancel":
		return cancel(db, v["run"], v["reason"], d.GH, out, errout, fail)
	case "engineer-result":
		return engineer(db, report, dir, d, n, out, errout)
	case "mark-blocked":
		run, e := db.CommandMarkBlocked(v["run"], v["reason"])
		if e != nil {
			return fail(e)
		}
		db.Close()
		if e = n.CommentBlocked(run.Repository, run.Issue, run.RunID, run.BlockReason, run.TaskSource); e != nil {
			fmt.Fprintf(errout, "WARN: blocked GitHub notification raised for %s#%d: %s: %s\n", v["repo"], issue, class(e), e)
		}
		fmt.Fprintf(errout, "%s#%d: status=%s block_reason=%s\n", v["repo"], issue, run.Status, repr(stringValue(run.BlockReason)))
		return 0
	case "model-settings":
		p := o.positionals
		fetch := d.ModelList
		if fetch == nil {
			fetch = func(ctx context.Context, engine string) ([]byte, error) {
				discoveryHome := d.Home
				if engine == "sakana" {
					discoveryHome = d.sakanaHome
				}
				if discoveryHome == nil {
					return nil, errors.New("model discovery home is unavailable")
				}
				home, err := discoveryHome()
				if err != nil {
					return nil, err
				}
				return fetchModelList(ctx, engine, home, d.Environment)
			}
		}
		if interactiveModels {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			choose := d.SelectModelSetting
			if choose == nil {
				choose = func(prompt ModelSettingsPrompt) (int, error) { return selectModelSetting(ctx, prompt, d.Input, out) }
			}
			if e := editModelSettings(ctx, db, fetch, d.ModelListWait, choose); e != nil && !errors.Is(e, errModelSettingsQuit) {
				fmt.Fprintf(errout, "Model settings command failed: %s\n", e)
				return 1
			}
			return 0
		}
		if p[0] == "set" {
			if e := setModel(context.Background(), db, p[1], p[2], p[3], p[4], fetch, d.ModelListWait); e != nil {
				fmt.Fprintf(errout, "Model settings command failed: %s\n", e)
				return 1
			}
			return 0
		}
		_, e := db.ModelSettings(context.Background(), o.positionals[0], o.positionals[1:], func(result *store.ModelSettingsSnapshot) error {
			if v["json"] != "" {
				raw, e := result.JSON()
				if e != nil {
					return e
				}
				fmt.Fprintln(out, string(raw))
			} else {
				showModel(result, out)
			}
			return nil
		})
		if e != nil {
			return fail(e)
		}
		return 0

	case "mark-pr-open":
		return markPR(db, o, issue, pr, d, errout, fail)
	case "record-ci-failure-classification":
		return classifyCI(db, o, issue, d, errout, usage, fail)
	}
	return 1
}
func checked(d Dependencies, tree string) (string, error) {
	return gittext.CheckedHead(d.Git, d.Environment, tree)
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
