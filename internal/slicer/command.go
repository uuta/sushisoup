package slicer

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
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

type options struct {
	repo, config, goal, goalFile string
	source, parent, limit        int
	create, dry, json            bool
	model                        store.ReviewModelPolicy
	configGiven                  bool
}

var repositoryName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	f := flag.NewFlagSet("slice", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&o.repo, "repo", "", "configured GitHub repository (owner/name)")
	f.StringVar(&o.config, "config", "", "repositories.yml path")
	f.StringVar(&o.goal, "goal", "", "goal text")
	f.StringVar(&o.goalFile, "goal-file", "", "file containing goal text")
	f.IntVar(&o.source, "from-issue", 0, "open issue to use as the goal")
	f.IntVar(&o.parent, "parent", 0, "open issue to link the created slices under")
	f.IntVar(&o.limit, "max-slices", 3, "maximum slices (1–5)")
	f.BoolVar(&o.create, "create", false, "publish the validated slices")
	f.BoolVar(&o.dry, "dry-run", false, "preview without publishing (default)")
	f.BoolVar(&o.json, "json", false, "emit JSON")
	f.StringVar(&o.model.Engine, "engine", "", "override PM engine")
	f.StringVar(&o.model.Model, "model", "", "override PM model")
	f.StringVar(&o.model.Effort, "effort", "", "override PM reasoning effort")
	f.Usage = func() {
		fmt.Fprintln(f.Output(), "usage: sushisoup slice --repo owner/name (--goal text | --goal-file path | --from-issue N) [options]")
		f.PrintDefaults()
	}
	if err := f.Parse(args); err != nil {
		return o, err
	}
	given := make(map[string]bool)
	f.Visit(func(flag *flag.Flag) { given[flag.Name] = true })
	o.configGiven = given["config"]
	sources := 0
	for _, name := range []string{"goal", "goal-file", "from-issue"} {
		if given[name] {
			sources++
		}
	}
	switch {
	case f.NArg() != 0 || !repositoryName.MatchString(o.repo):
		return o, errors.New("expected --repo owner/name and no positional arguments")
	case sources != 1 || given["goal"] && !nonblank(o.goal) || given["goal-file"] && !nonblank(o.goalFile) || given["from-issue"] && o.source < 1:
		return o, errors.New("provide exactly one non-empty goal, goal file or positive source issue")
	case given["parent"] && o.parent < 1:
		return o, errors.New("--parent must be a positive issue number")
	case o.limit < 1 || o.limit > 5:
		return o, errors.New("--max-slices must be between 1 and 5")
	case o.create && o.dry:
		return o, errors.New("--create and --dry-run are mutually exclusive")
	case given["engine"] || given["model"] || given["effort"]:
		if err := validateModel(o.model); err != nil {
			return o, err
		}
	}
	return o, nil
}

func validateModel(policy store.ReviewModelPolicy) error {
	for _, token := range []string{policy.Engine, policy.Model, policy.Effort} {
		if token == "" || strings.HasPrefix(token, "-") || strings.ContainsFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return errors.New("provide non-empty tokens for all of --engine, --model and --effort")
		}
	}
	if strings.EqualFold(policy.Engine, "astra") {
		return errors.New("astra is unavailable for slice planning")
	}
	return nil
}

func Command(args []string, load runtimeenv.Loader, stdout, stderr io.Writer) int {
	o, err := parse(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	env, err := load()
	if err == nil {
		ctx, cancel := signal.NotifyContext(env.CommandContext(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		err = run(ctx, o, env, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "slice: %v\n", err)
		return 1
	}
	return 0
}

func repository(ctx context.Context, o options, env runtimeenv.Environment) (string, error) {
	home, err := env.Home()
	if err != nil {
		return "", err
	}
	source := env.Get("SUSHISOUP_SOURCE_CHECKOUT")
	if !o.configGiven && (!filepath.IsAbs(home) || source != "" && !filepath.IsAbs(source)) {
		return "", errors.New("implicit repository configuration requires absolute HOME and SUSHISOUP_SOURCE_CHECKOUT paths")
	}
	configPath, err := launcher.FindConfig(source, home, o.config, o.configGiven)
	if err != nil {
		return "", err
	}
	repositories, err := config.LoadRepositoriesContext(ctx, configPath, env.Child())
	if err != nil {
		return "", err
	}
	var checkout string
	for _, repo := range repositories {
		if strings.EqualFold(repo.FullName, o.repo) {
			if checkout != "" {
				return "", fmt.Errorf("ambiguous configuration for %s", o.repo)
			}
			checkout = repo.MainCheckout()
		}
	}
	if !filepath.IsAbs(checkout) {
		return "", fmt.Errorf("%s requires an absolute checkout in %s", o.repo, configPath)
	}
	return filepath.EvalSymlinks(checkout)
}

func run(ctx context.Context, o options, env runtimeenv.Environment, stdout io.Writer) error {
	checkout, err := repository(ctx, o, env)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(checkout)
	if err != nil {
		return err
	}
	defer root.Close()
	github := githubClient{repo: o.repo, call: gh.WithContext(ctx, env.Child())}
	goal := o.goal
	var source, parent issue
	if o.goalFile != "" {
		raw, err := reviewprocess.ReadArtifact(o.goalFile)
		if err != nil {
			return err
		}
		goal = string(raw)
	}
	if o.source != 0 {
		source, err = github.openIssue(o.source, "title,body,state,labels")
		if err != nil {
			return err
		}
		goal = source.Title + "\n\n" + source.Body
	}
	if o.parent != 0 {
		parent, err = github.openIssue(o.parent, "state,id")
		if err != nil {
			return err
		}
		if parent.ID == "" {
			return fmt.Errorf("parent #%d did not return a GraphQL ID", o.parent)
		}
	}
	if !nonblank(goal) {
		return errors.New("goal is empty")
	}

	policy := o.model
	if policy.Engine == "" {
		policy, err = store.ReadPMModel(ctx, env.Get("SUSHISOUP_DATABASE_URL"))
		if err != nil {
			return err
		}
	}
	if err := validateModel(policy); err != nil {
		return err
	}
	raw, err := draftSlices(ctx, goal, checkout, o, env, policy)
	if err != nil {
		return err
	}
	draft, order, err := validate(raw, o.limit, root)
	if err != nil {
		return err
	}
	var created []int
	if o.create {
		crossReference := slices.ContainsFunc(source.Labels, func(label issueLabel) bool { return label.Name == "observation" })
		created, err = github.publish(draft, order, parent.ID, o.source, crossReference)
		if err != nil {
			return err
		}
	}
	return output(stdout, o.json, draft, order, created)
}

func output(w io.Writer, asJSON bool, draft plan, order, created []int) error {
	if asJSON {
		ordered := plan{Slices: make([]contract, 0, len(order))}
		positions := make([]int, len(order))
		for index, original := range order {
			positions[original] = index
		}
		for _, original := range order {
			c := draft.Slices[original]
			c.DependsOn = slices.Clone(c.DependsOn)
			for index, dep := range c.DependsOn {
				c.DependsOn[index] = positions[dep]
			}
			ordered.Slices = append(ordered.Slices, c)
		}
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(struct {
			plan
			IssueNumbers []int `json:"issue_numbers,omitempty"`
		}{ordered, created})
	}
	if len(created) != 0 {
		_, err := fmt.Fprintf(w, "Created %s\n", issueRefs(created))
		return err
	}
	for _, index := range order {
		c := draft.Slices[index]
		body := render(c, func(dep int) string { return markdownText(draft.Slices[dep].Title) })
		if _, err := fmt.Fprintf(w, "# %s\n\n%s\n", markdownText(c.Title), body); err != nil {
			return err
		}
	}
	return nil
}

const planningTimeout = 5 * time.Minute
