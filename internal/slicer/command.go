// Package slicer drafts and optionally publishes standalone issue contracts.
package slicer

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

//go:embed prompt.txt
var plannerPrompt string

//go:embed schema.json
var planSchema []byte

var (
	repoPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
	tokenPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$`)
)

type options struct {
	repo, goal, goalFile, configPath string
	source, parent, maximum          int
	create, dryRun, json             bool
	configGiven, modelGiven          bool
	model                            store.ReviewModelPolicy
}

func parse(args []string, out, errout io.Writer) (options, error) {
	var o options
	f := flag.NewFlagSet("slice", flag.ContinueOnError)
	f.SetOutput(errout)
	f.Usage = func() {
		w := f.Output()
		fmt.Fprintln(w, "Usage: sushisoup slice --repo owner/name (--goal text | --goal-file path | --from-issue number) [options]")
		f.PrintDefaults()
	}
	f.StringVar(&o.repo, "repo", "", "configured repository")
	f.StringVar(&o.goal, "goal", "", "goal text")
	f.StringVar(&o.goalFile, "goal-file", "", "file containing the goal")
	f.IntVar(&o.source, "from-issue", 0, "open issue to use as the goal")
	f.IntVar(&o.parent, "parent", 0, "open issue to link created slices under")
	f.IntVar(&o.maximum, "max-slices", 3, "maximum slices (1–5)")
	f.StringVar(&o.configPath, "config", "", "repositories.yml path")
	f.BoolVar(&o.json, "json", false, "emit the validated plan and any created issue numbers as JSON")
	f.BoolVar(&o.dryRun, "dry-run", false, "preview the plan (default)")
	f.BoolVar(&o.create, "create", false, "publish the slices to GitHub")
	f.StringVar(&o.model.Engine, "engine", "", "override the PM engine")
	f.StringVar(&o.model.Model, "model", "", "override the PM model")
	f.StringVar(&o.model.Effort, "effort", "", "override the PM effort")
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		f.SetOutput(out)
	}
	if err := f.Parse(args); err != nil {
		return o, err
	}

	given := make(map[string]bool)
	f.Visit(func(f *flag.Flag) { given[f.Name] = true })
	sources := 0
	for _, name := range []string{"goal", "goal-file", "from-issue"} {
		if given[name] {
			sources++
		}
	}
	switch {
	case f.NArg() != 0:
		return o, errors.New("unexpected positional arguments")
	case !repoPattern.MatchString(o.repo):
		return o, errors.New("--repo must be owner/name")
	case sources != 1:
		return o, errors.New("supply exactly one of --goal, --goal-file or --from-issue")
	case given["goal"] && strings.TrimSpace(o.goal) == "", given["goal-file"] && strings.TrimSpace(o.goalFile) == "":
		return o, errors.New("goal or goal file path is empty")
	case given["from-issue"] && o.source <= 0, given["parent"] && o.parent <= 0:
		return o, errors.New("issue numbers must be positive")
	case o.maximum < 1 || o.maximum > 5:
		return o, errors.New("--max-slices must be between 1 and 5")
	case given["dry-run"] && given["create"]:
		return o, errors.New("--dry-run and --create are mutually exclusive")
	}
	o.configGiven = given["config"]
	o.modelGiven = given["engine"] || given["model"] || given["effort"]
	if o.modelGiven {
		if err := validateModel(o.model); err != nil {
			return o, err
		}
	}
	return o, nil
}

func validateModel(model store.ReviewModelPolicy) error {
	if strings.EqualFold(model.Engine, "astra") {
		return errors.New("astra is not supported for slice planning")
	}
	for _, value := range []string{model.Engine, model.Model, model.Effort} {
		if !tokenPattern.MatchString(value) {
			return errors.New("--engine, --model and --effort must all be non-empty model tokens")
		}
	}
	return nil
}

func Command(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	o, err := parse(args, out, errout)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		fmt.Fprintf(errout, "slice: %v\n", err)
		return 2
	}
	env, err := load()
	if err == nil {
		ctx, stop := signal.NotifyContext(env.CommandContext(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = run(ctx, o, env, out)
	}
	if err != nil {
		fmt.Fprintf(errout, "slice: %v\n", err)
		return 1
	}
	return 0
}

func run(ctx context.Context, o options, env runtimeenv.Environment, out io.Writer) error {
	checkout, err := configuredCheckout(ctx, o, env)
	if err != nil {
		return err
	}
	gh := githubClient{ctx: ctx, repo: o.repo, env: env.Child()}
	var source, parent issueView
	switch {
	case o.goalFile != "":
		content, err := os.ReadFile(o.goalFile)
		if err != nil {
			return err
		}
		o.goal = string(content)
	case o.source != 0:
		source, err = gh.openIssue(o.source)
		if err != nil {
			return err
		}
		o.goal = fmt.Sprintf("Issue #%d: %s\n\n%s", o.source, source.Title, source.Body)
	}
	if strings.TrimSpace(o.goal) == "" {
		return errors.New("goal is empty")
	}
	if o.create && o.parent != 0 {
		parent, err = gh.openIssue(o.parent)
		if err != nil {
			return err
		}
		if parent.ID == "" {
			return fmt.Errorf("parent issue #%d has no GitHub node ID", o.parent)
		}
	}

	draft, err := draftPlan(ctx, o, env, checkout)
	if err != nil {
		return err
	}
	if o.create {
		created, err := gh.publish(o, draft, source, parent)
		if err != nil {
			return err
		}
		return printResult(out, o.json, draft, created)
	}
	return printResult(out, o.json, draft, nil)
}

func configuredCheckout(ctx context.Context, o options, env runtimeenv.Environment) (string, error) {
	home, err := env.Home()
	if err != nil {
		return "", err
	}
	child := env.Child()
	source := env.Get("SUSHISOUP_SOURCE_CHECKOUT")
	if !o.configGiven && source != "" && !filepath.IsAbs(source) {
		return "", errors.New("SUSHISOUP_SOURCE_CHECKOUT must be absolute")
	}
	path, err := launcher.FindConfig(source, home, o.configPath, o.configGiven)
	if err != nil {
		return "", err
	}
	repos, err := config.LoadRepositoriesContext(ctx, path, child)
	if err != nil {
		return "", err
	}
	var checkout string
	for _, repo := range repos {
		if !strings.EqualFold(repo.FullName, o.repo) {
			continue
		}
		if checkout != "" {
			return "", fmt.Errorf("%s has multiple repository configuration entries", o.repo)
		}
		if repo.MainCheckoutPath == "" && (!filepath.IsAbs(repo.WorkspaceRoot) || strings.TrimSpace(repo.DefaultBranch) == "") {
			return "", fmt.Errorf("%s needs an absolute workspace_root and a default_branch or main_checkout_path", o.repo)
		}
		checkout = repo.MainCheckout()
	}
	if checkout == "" {
		return "", fmt.Errorf("%s is not configured in %s", o.repo, path)
	}
	checkout, err = filepath.EvalSymlinks(checkout)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(checkout, ".git")); err != nil {
		return "", fmt.Errorf("configured main checkout %s: %w", checkout, err)
	}
	return checkout, nil
}

func resolveModel(ctx context.Context, o options, env runtimeenv.Environment) (store.ReviewModelPolicy, error) {
	if o.modelGiven {
		return o.model, nil
	}
	model := store.ReviewModelPolicy{Engine: store.DefaultPMEngine, Model: store.DefaultPMModel, Effort: store.DefaultPMEffort}
	if database := strings.TrimSpace(env.Get("SUSHISOUP_DATABASE_URL")); database != "" {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var err error
		model, err = store.ReadPMModel(ctx, env.Get)
		if err != nil {
			return store.ReviewModelPolicy{}, errors.New("cannot read the PM model setting from PostgreSQL")
		}
	}
	return model, validateModel(model)
}

func draftPlan(ctx context.Context, o options, env runtimeenv.Environment, checkout string) (result plan, err error) {
	model, err := resolveModel(ctx, o, env)
	if err != nil {
		return plan{}, err
	}
	// Linux's sandbox masks host /tmp. Keep the schema visible on its
	// read-only root alongside the host-side logs.
	tmp, err := filepath.EvalSymlinks("/var/tmp")
	if err != nil {
		return plan{}, err
	}
	relative, err := filepath.Rel(checkout, tmp)
	if err != nil || (relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))) {
		return plan{}, errors.New("slice scratch must be outside the configured checkout")
	}
	scratch, err := os.MkdirTemp(tmp, "sushisoup-slice-")
	if err != nil {
		return plan{}, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()

	schema := filepath.Join(scratch, "schema.json")
	rawSchema, err := providerSchema(model.Engine)
	if err != nil {
		return plan{}, err
	}
	if err := os.WriteFile(schema, rawSchema, 0600); err != nil {
		return plan{}, err
	}
	argv, err := reviewprocess.CLIArgv(model.Engine, model.Model, model.Effort, schema)
	if err != nil {
		return plan{}, err
	}
	input, err := json.Marshal(o.goal)
	if err != nil {
		return plan{}, err
	}
	prompt := fmt.Sprintf("%s\nRepository: %s\nMaximum slices: %d\nGoal (JSON string): %s\n", plannerPrompt, o.repo, o.maximum, input)
	if runtime.GOOS == "darwin" && model.Engine == "codex" {
		context, err := macCodexContext(ctx, checkout, env.Child())
		if err != nil {
			return plan{}, err
		}
		prompt += context
	}
	prompt, err = reviewprocess.ProviderPrompt("", prompt, model.Engine, schema)
	if err != nil {
		return plan{}, err
	}
	ignorePathCase := caseInsensitiveCheckout(checkout)
	runner := reviewprocess.Runner{}
	_, err = runner.Run(reviewprocess.Options{
		Argv: argv, Engine: model.Engine, Prompt: prompt, Worktree: checkout,
		LogDir: filepath.Join(scratch, "logs"), ServiceDir: checkout,
		Deadline: time.Now().Add(5 * time.Minute), Cancelled: func() bool { return ctx.Err() != nil },
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "TMPDIR":
				return scratch, true
			case runtimeenv.FileKey, "GH_CONFIG_DIR", "XDG_CONFIG_HOME", "PGPASSFILE", "PGSERVICEFILE":
				return env.Lookup(key)
			default:
				return env.ChildLookup(key)
			}
		},
		SakanaHome: env.SakanaHome, RuntimeEnvFile: env.LoadedFile(),
		ExternalScratch: scratch, MaxOutputBytes: 8 << 20,
		Validate: func(value any) error {
			var err error
			result, err = validatePlan(value, o.maximum, ignorePathCase)
			return err
		},
	})
	return result, err
}

// Codex strict structured output requires every property on the wire. The
// planner represents absent optional values as null for keys and [] for checks.
func providerSchema(engine string) ([]byte, error) {
	if engine != "codex" {
		return planSchema, nil
	}
	raw, err := pyjson.Decode(planSchema)
	if err != nil {
		return nil, err
	}
	root := raw.(*pyjson.Object)
	properties := root.Get("properties").(*pyjson.Object)
	list := properties.Get("slices").(*pyjson.Object)
	item := list.Get("items").(*pyjson.Object)
	required := item.Get("required").([]any)
	item.Set("required", append(required, "key", "before_merge_checks"))
	return pyjson.Encode(root, pyjson.Unicode)
}
