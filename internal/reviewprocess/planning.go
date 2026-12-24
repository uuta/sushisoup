package reviewprocess

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

type PlanOptions struct {
	Checkout, Engine, Model, Effort, Prompt string
	Schema                                  []byte
	Deadline                                time.Time
	Environment                             runtimeenv.Environment
	Cancelled                               func() bool
}

// planningInvocation stages only the schema and provider state in private
// scratch. The checkout is supplied independently as committed source excerpts and a tracked path inventory.
type planningInvocation struct {
	directory string
	inputs    []string
	worktree  bool
}

func (r *Runner) Plan(p PlanOptions) (any, error) {
	if p.Engine == "sakana" {
		return nil, errors.New("slice planning cannot isolate Sakana file reads; select a different PM engine or override the model triple")
	}
	parent, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return nil, err
	}
	tree, err := os.Stat(p.Checkout)
	if err != nil {
		return nil, err
	}
	for candidate := parent; ; candidate = filepath.Dir(candidate) {
		stat, err := os.Stat(candidate)
		if err != nil {
			return nil, err
		}
		if os.SameFile(stat, tree) {
			return nil, errors.New("planner scratch must be outside the checkout")
		}
		if filepath.Dir(candidate) == candidate {
			break
		}
	}
	scratch, err := os.MkdirTemp(parent, "sushisoup-slice-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	schemaPath := filepath.Join(scratch, "schema.json")
	if err := os.WriteFile(schemaPath, p.Schema, 0600); err != nil {
		return nil, err
	}
	home, err := p.Environment.Home()
	if err != nil || !filepath.IsAbs(home) {
		return nil, errors.New("slice planner requires an absolute home directory")
	}
	argv, err := CLIArgv(p.Engine, p.Model, p.Effort, schemaPath)
	if err != nil {
		return nil, err
	}
	planning := &planningInvocation{directory: scratch}
	switch p.Engine {
	case "codex":
		if err := os.Mkdir(filepath.Join(scratch, "codex"), 0700); err != nil {
			return nil, err
		}
		// Disable local reads, execution and connected tools. The clean
		// workspace and isolated CODEX_HOME also exclude project instructions,
		// user plugins, hooks, MCP servers, and user command approvals.
		argv = []string{"codex", "-a", "never", "exec", "--ignore-user-config", "--ephemeral", "--json",
			"--skip-git-repo-check", "-s", "read-only", "-m", p.Model,
			"-c", "model_reasoning_effort=" + strconv.Quote(p.Effort),
			"-c", "features.shell_tool=false", "-c", "features.view_image=false",
			"-c", "features.apps=false", "-c", "features.plugins=false",
			"-c", "features.multi_agent=false",
			"-c", "features.browser_use=false", "-c", "features.in_app_browser=false",
			"-c", "features.image_generation=false", "-c", "mcp_servers={}",
			"-c", `web_search="disabled"`, "--output-schema", schemaPath, "-"}
		planning.inputs = []string{"schema.json"}
		codexHome := p.Environment.Get("CODEX_HOME")
		if codexHome == "" {
			codexHome = filepath.Join(home, ".codex")
		}
		if !filepath.IsAbs(codexHome) {
			return nil, errors.New("slice planner requires an absolute CODEX_HOME")
		}
		if err := planning.stageAuth(filepath.Join(codexHome, "auth.json"), "codex/auth.json"); err != nil {
			return nil, errors.New("read Codex login for the isolated planner")
		}
	case "claude":
		argv = []string{"claude", "-p", "--model", p.Model, "--effort", p.Effort, "--output-format", "stream-json",
			"--verbose", "--json-schema", string(p.Schema), "--permission-mode", "dontAsk",
			"--tools", "", "--setting-sources", "", "--disable-slash-commands",
			"--settings", `{"disableAllHooks":true}`, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
			"--no-session-persistence"}
	case "agy":
		// Headless requests cannot approve commands. Deny rules also win over
		// an account-level allow rule.
		argv[len(argv)-1] = `{"agentMode":"","toolPermission":"request-review","historySize":0,"permissions":{"allow":[],"deny":["command(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","download_url(*)","mcp(*)"]}}`
	case "opencode":
		dataHome := p.Environment.Get("XDG_DATA_HOME")
		if dataHome == "" {
			dataHome = filepath.Join(home, ".local", "share")
		}
		if !filepath.IsAbs(dataHome) {
			return nil, errors.New("slice planner requires an absolute XDG_DATA_HOME")
		}
		if err := planning.stageAuth(filepath.Join(dataHome, "opencode", "auth.json"), "data/opencode/auth.json"); err != nil {
			return nil, errors.New("read opencode login for the isolated planner")
		}
		p.Prompt += "\n\nReturn only JSON matching this schema:\n" + string(p.Schema)
	}
	lookup := func(name string) (string, bool) {
		if name == "HOME" {
			return home, true
		}
		return p.Environment.ChildLookup(name)
	}
	return r.Run(Options{
		Argv: argv, Prompt: p.Prompt, Engine: p.Engine, Worktree: p.Checkout,
		LogDir: filepath.Join(scratch, "logs"), Deadline: p.Deadline,
		LookupEnv: lookup, RuntimeEnvFile: p.Environment.LoadedFile(), SakanaHome: p.Environment.SakanaHome,
		Cancelled: p.Cancelled, Validate: func(any) error { return nil }, planning: planning,
	})
}

func (p *planningInvocation) stageAuth(source, target string) error {
	auth, err := ReadArtifact(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dest := filepath.Join(p.directory, target)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(dest, auth, 0600); err != nil {
		return err
	}
	p.inputs = append(p.inputs, target)
	return nil
}

func (o Options) slicePlanning() bool { return o.planning != nil && !o.planning.worktree }

func (o Options) competitionScratch() (*planningInvocation, error) {
	dir, err := os.MkdirTemp("/tmp", "sushisoup-competition-")
	if err != nil {
		return nil, err
	}
	p := &planningInvocation{directory: dir, worktree: true}
	home, _ := o.LookupEnv("HOME")
	home = pathutil.Join(o.Worktree, home)
	switch o.Engine {
	case "codex":
		codexHome, _ := o.LookupEnv("CODEX_HOME")
		if codexHome == "" {
			codexHome = filepath.Join(home, ".codex")
		}
		err = os.Mkdir(filepath.Join(dir, "codex"), 0700)
		if err == nil {
			err = p.stageAuth(pathutil.Join(o.Worktree, codexHome, "auth.json"), "codex/auth.json")
		}
	case "opencode":
		// Headless opencode uses the runner's default data directory. Give
		// this call its own writable history with just the login staged.
		err = p.stageAuth(filepath.Join(home, ".local/share/opencode/auth.json"), "data/opencode/auth.json")
	}
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return p, nil
}

// The outer OS sandbox confines Codex and all of its commands. Its Linux
// namespace disables nested user namespaces, so Codex must skip its inner
// command sandbox. Only the competition path may change this argument.
func competitionCodexArgs(argv []string) []string {
	i := slices.Index(argv, "-s")
	if i > 0 && i+1 < len(argv) && argv[i+1] == "read-only" {
		argv = slices.Replace(argv, i, i+2, "-s", "danger-full-access",
			"-c", "mcp_servers={}", "-c", "features.apps=false", "-c", "features.plugins=false")
		argv = slices.Insert(argv, 1, "-a", "never")
	}
	return argv
}

func planningSandboxArgv(o Options, argv []string, scratch, platform, sandbox string) ([]string, error) {
	if platform != "darwin" || sandbox == "" {
		return nil, sandboxUnavailable(o.Engine)
	}
	scratch, err := pathutil.RealPath(scratch)
	if err != nil {
		return nil, sandboxUnavailable(o.Engine)
	}
	if o.PlanningCompetition {
		worktree, err := pathutil.RealPath(o.Worktree)
		if err != nil || inside(worktree, scratch) {
			return nil, sandboxUnavailable(o.Engine)
		}
	}
	quoted, err := pyjson.Encode(scratch, pyjson.ASCII)
	if err != nil {
		return nil, err
	}
	profile := `(version 1)(allow default)(deny file-write*)(allow file-write* (literal "/dev/null") (subpath ` + string(quoted) + `))`
	if o.Engine == "claude" && o.PlanningCompetition {
		profile += `(allow file-write* (subpath "/private/tmp/claude-` + strconv.Itoa(os.Getuid()) + `")(regex #"^/private/tmp/claude-[0-9a-f]+-cwd$"))`
	}
	if o.Engine == "agy" {
		profile += `(allow file-write* (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+$"))`
	}
	home, _ := o.LookupEnv("HOME")
	explicit, _ := o.LookupEnv(runtimeenv.FileKey)
	secrets, err := runtimeEnvCandidates(o, home, true, explicit)
	if err != nil {
		return nil, sandboxUnavailable(o.Engine)
	}
	if identity := o.RuntimeEnvFile; identity != nil {
		if identity.Path == "" {
			return nil, sandboxUnavailable(o.Engine)
		}
		secrets = append(secrets, identity.Path)
	}
	for _, secret := range secrets {
		quoted, err := pyjson.Encode(secret, pyjson.ASCII)
		if err != nil {
			return nil, err
		}
		profile += fmt.Sprintf("(deny file-read* (literal %s))", quoted)
	}
	dirs, files, err := o.competitionCredentialPaths()
	if err != nil {
		return nil, sandboxUnavailable(o.Engine)
	}
	for _, group := range []struct {
		paths []string
		rule  string
	}{{dirs, "subpath"}, {files, "literal"}} {
		for _, path := range group.paths {
			quoted, err := pyjson.Encode(path, pyjson.ASCII)
			if err != nil {
				return nil, sandboxUnavailable(o.Engine)
			}
			profile += fmt.Sprintf("(deny file-read* (%s %s))", group.rule, quoted)
		}
	}
	return append([]string{sandbox, "-p", profile}, argv...), nil
}

const opencodePlanningConfig = `{"update":"disable","agents":{"sushisoup-review":{"mode":"primary","permissions":[{"action":"*","resource":"*","effect":"deny"}]}}}`

func (p *planningInvocation) childArgs(argv []string, scratch string) []string {
	result := make([]string, len(argv))
	for i, arg := range argv {
		result[i] = strings.ReplaceAll(arg, p.directory+"/schema.json", scratch+"/schema.json")
	}
	return result
}
