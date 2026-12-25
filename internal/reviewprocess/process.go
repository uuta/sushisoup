// Package reviewprocess runs one isolated, bounded model invocation. It owns
// only that invocation's session, never process IDs loaded from durable state.
package reviewprocess

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/uuta/sushisoup"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytemp"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"golang.org/x/sys/unix"
)

var environmentNames = []string{"HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "LC_ALL", "SHELL", "TERM", "CODEX_HOME", "CLAUDE_CONFIG_DIR"}

const bubblewrapSetupTimeout = 2 * time.Second
const claudeNoHooks = `{"disableAllHooks":true}`

type Func func(Options) (any, error)

func (f Func) Run(o Options) (any, error) { return f(o) }

type Runner struct{ Temp pytemp.Cache }
type Options struct {
	Argv                             []string
	Prompt, Engine, Worktree, LogDir string
	ServiceDir                       string // gettempdir's final fallback is the parent's cwd.
	Deadline                         time.Time
	LookupEnv                        func(string) (string, bool)
	SakanaHome                       func() (string, error) // Resolves an absolute HOME in the owner's context.
	RuntimeEnvFile                   *runtimeenv.FileIdentity
	Cancelled                        func() bool
	OnEvent                          func(*pyjson.Object) error
	OnUsage                          func(Usage)
	OnStarted                        func(pid, pgid int) error // Refusal stops this invocation's owned group.
	Validate                         func(any) error
	Grace                            time.Duration
	MaxOutputBytes                   int64
	PlanningCompetition              bool // Private provider writes and no candidate logs in the worktree.
	planning                         *planningInvocation
	claudeRenewalTimeout             time.Duration
}

func executionError(code reviewprotocol.Code) error {
	return &reviewprotocol.Error{Class: string(reviewprotocol.ClassReviewExecutionError), Code: string(code), Uncertain: code == reviewprotocol.CodeProcessCleanupUncertain}
}
func sandboxUnavailable(engine string) error {
	switch engine {
	case "codex":
		return executionError(reviewprotocol.CodeCodexReadOnlySandboxUnavailable)
	case "agy":
		return executionError(reviewprotocol.CodeAgyReadOnlySandboxUnavailable)
	case "opencode":
		return executionError(reviewprotocol.CodeOpencodeReadOnlySandboxUnavailable)
	case "sakana":
		return executionError(reviewprotocol.CodeSakanaReadOnlySandboxUnavailable)
	default:
		return executionError(reviewprotocol.CodeClaudeReadOnlySandboxUnavailable)
	}
}

func fileError(err error) error {
	class := reviewprotocol.ClassOSError
	switch {
	case errors.Is(err, os.ErrNotExist):
		class = reviewprotocol.ClassFileNotFoundError
	case errors.Is(err, os.ErrExist):
		class = reviewprotocol.ClassFileExistsError
	case errors.Is(err, os.ErrPermission):
		class = reviewprotocol.ClassPermissionError
	case errors.Is(err, syscall.EISDIR):
		class = reviewprotocol.ClassIsADirectoryError
	case errors.Is(err, syscall.ENOTDIR):
		class = reviewprotocol.ClassNotADirectoryError
	}
	return reviewprotocol.NewError(class, err.Error())
}

func CLIArgv(engine, model, effort, schema string) ([]string, error) {
	switch engine {
	case "codex":
		return []string{"codex", "exec", "--ignore-user-config", "--ephemeral", "--json", "-m", model, "-c", `model_reasoning_effort="` + effort + `"`, "-s", "read-only", "--output-schema", schema, "-"}, nil
	case "opencode":
		return []string{"opencode", "run", "--standalone", "--format", "json", "--archived", "--agent", "sushisoup-review", "-m", model + "#" + effort}, nil
	case "sakana":
		return []string{"sakana", "exec", "--json", "--permission-mode", "read-only", "--deny-network", "--no-web-search", "--model", model, "--effort", effort, "-"}, nil
	case "agy", "claude":
		raw, err := ReadArtifact(schema)
		if err != nil {
			return nil, fileError(err)
		}
		if !utf8.Valid(raw) {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "invalid UTF-8")
		}
		if engine == "agy" {
			return agyCLIArgv(model, effort, string(raw)), nil
		}
		return []string{"claude", "-p", "--model", model, "--effort", effort, "--output-format", "stream-json", "--verbose", "--json-schema", string(raw), "--permission-mode", "dontAsk", "--tools", "Read,Grep,Glob,Bash", "--allowedTools", "Read", "Grep", "Glob", "Bash(git show:*)", "Bash(git diff:*)", "Bash(git log:*)", "Bash(git status:*)", "--disable-slash-commands", "--settings", claudeNoHooks, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--no-session-persistence"}, nil
	default:
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "unsupported review engine")
	}
}

func SandboxArgv(argv []string, scratch, platform string, available bool, uid int) ([]string, error) {
	if platform != "darwin" || !available {
		return nil, executionError(reviewprotocol.CodeClaudeReadOnlySandboxUnavailable)
	}
	resolved, err := pathutil.RealPath(scratch)
	if err != nil {
		return nil, fileError(err)
	}
	quoted, err := pyjson.Encode(resolved, pyjson.ASCII)
	if err != nil {
		return nil, err
	}
	profile := `(version 1)(allow default)(deny file-write*)(allow file-write* (literal "/dev/null") (subpath ` + string(quoted) + `)(subpath "/private/tmp/claude-` + strconv.Itoa(uid) + `")(regex #"^/private/tmp/claude-[0-9a-f]+-cwd$"))`
	return append([]string{"/usr/bin/sandbox-exec", "-p", profile}, argv...), nil
}

const claudeToolLimit = "Bash accepts only git show, git diff, git log and git status. All other programs are denied, including git rev-parse, cat, ls and xxd. Compound commands are denied if any part is not allowed. Use Read, Grep and Glob for files."

func ProviderPrompt(tipsCheckout, prompt, engine, schema string) (string, error) {
	if engine == "claude" {
		prompt += "\n\n" + claudeToolLimit
	}
	prompt, err := InteractiveProviderPrompt(tipsCheckout, prompt, engine)
	if err != nil {
		return "", err
	}
	var limits string
	switch engine {
	case "agy":
		return prompt + "\n\n" + agyToolLimit, nil
	case "opencode":
		limits = "Shell accepts only git show, git diff, git log and git status. Use read, grep and glob for files. All other tools and shell commands are denied."
	case "sakana":
		limits = "Use read, grep and glob for files. Use the shell only for git show, git diff, git log and git status. Do not write files, use the network, or search the web."
	default:
		return prompt, nil
	}
	raw, err := ReadArtifact(schema)
	if err != nil {
		return "", fileError(err)
	}
	if !utf8.Valid(raw) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "invalid UTF-8")
	}
	return prompt + "\n\n" + limits + "\n\nReturn only JSON matching this schema:\n" + string(raw), nil
}

// InteractiveProviderPrompt adds provider tips without headless tool limits.
func InteractiveProviderPrompt(tipsCheckout, prompt, engine string) (string, error) {
	if !supportedEngine(engine) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "unsupported provider")
	}
	var raw []byte
	var err error
	if tipsCheckout == "" {
		raw, err = sushisoup.ProviderTips(engine)
	} else {
		raw, err = ReadArtifact(pathutil.Join(tipsCheckout, "app", "provider_tips", engine+".txt"))
	}
	if err != nil {
		return "", fileError(err)
	}
	if !utf8.Valid(raw) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "invalid UTF-8")
	}
	// TextIOWrapper uses universal newlines when reading provider tips.
	tips := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	if tips != "" {
		prompt += "\n\n" + tips
	}
	return prompt, nil
}

func supportedEngine(engine string) bool {
	switch engine {
	case "codex", "claude", "opencode", "agy", "sakana":
		return true
	default:
		return false
	}
}

type eventResult struct {
	engine       string
	terminal     int
	failed       bool
	signInFailed bool
	result       any
	validate     func(any) error
	strictJSON   bool
	usage        Usage
	onUsage      func(Usage)
}

func (p *eventResult) accept(line []byte) (*pyjson.Object, error) {
	value, err := pyjson.DecodeWithOptions(line, pyjson.DecodeOptions{RejectDuplicateKeys: p.strictJSON})
	if err != nil {
		return nil, executionError(reviewprotocol.CodeMalformedStream)
	}
	event, ok := value.(*pyjson.Object)
	if !ok {
		return nil, executionError(reviewprotocol.CodeMalformedStream)
	}
	kind := event.Get("type")
	if usage := parseUsage(p.engine, event); usage != nil && p.onUsage != nil && (p.engine != "agy" || p.terminal == 0) {
		if p.engine == "opencode" {
			p.usage.InputFresh += usage.InputFresh
			p.usage.CacheRead += usage.CacheRead
			p.usage.CacheWrite += usage.CacheWrite
			p.usage.Output += usage.Output
			n := int64(0)
			if p.usage.Reasoning != nil {
				n = *p.usage.Reasoning
			}
			if usage.Reasoning != nil {
				n += *usage.Reasoning
			}
			p.usage.Reasoning = &n
			usage = &p.usage
		}
		p.onUsage(*usage)
	}
	switch p.engine {
	case "codex", "sakana":
		if kind == "turn.failed" || kind == "error" {
			p.failed = true
		}
		if kind == "item.completed" {
			if item, ok := event.Get("item").(*pyjson.Object); ok && item.Get("type") == "agent_message" {
				p.result = item.Get("text")
			}
		}
		if kind == "turn.completed" {
			p.terminal++
		}
	case "opencode":
		if kind == "error" {
			p.failed = true
		}
		if part, ok := event.Get("part").(*pyjson.Object); ok {
			if kind == "text" {
				p.result = part.Get("text")
			}
			if kind == "step_finish" && part.Get("reason") == "stop" {
				p.terminal++
			}
		}
	case "agy":
		if event.Get("event") != "result" {
			break
		}
		res, ok := event.Get("result").(*pyjson.Object)
		if !ok {
			return nil, executionError(reviewprotocol.CodeMalformedStream)
		}
		p.terminal++
		p.failed = p.failed || res.Get("status") != "SUCCESS"
		p.result = res.Get("structured_output")
	case "claude":
		if kind == "result" {
			p.terminal++
			p.signInFailed = p.signInFailed || pyjson.Equal(event.Get("api_error_status"), 401)
			p.failed = p.failed || event.Get("is_error") != false || event.Get("subtype") != "success"
			p.result = event.Get("structured_output")
		}
	}
	return event, nil
}
func (p *eventResult) finish(code int) (any, error) {
	if p.signInFailed {
		return nil, executionError(reviewprotocol.CodeProviderSignInFailed)
	}
	if p.failed && (p.engine == "opencode" || p.engine == "agy" || p.engine == "sakana" || code == 0) {
		return nil, executionError(reviewprotocol.CodeProviderFailure)
	}
	if code != 0 {
		return nil, executionError(reviewprotocol.CodeNonzeroExit)
	}
	if p.terminal != 1 {
		return nil, executionError(reviewprotocol.CodeMissingOrDuplicateTerminal)
	}
	result := p.result
	var err error
	if text, ok := result.(string); ok && p.engine != "agy" {
		if p.engine == "sakana" {
			text = stripSakanaSessionTitle(text)
		}
		result, err = pyjson.DecodeWithOptions([]byte(text), pyjson.DecodeOptions{RejectDuplicateKeys: p.strictJSON})
		if err != nil {
			return nil, &reviewprotocol.Error{Class: string(reviewprotocol.ClassReviewExecutionError), Code: string(reviewprotocol.CodeInvalidFinalResult)}
		}
	}
	if p.validate != nil {
		err = p.validate(result)
	} else {
		_, err = reviewprotocol.ValidateReviewResult(result, "tmp/review-result.json", true)
	}
	if err != nil {
		if reviewprotocol.IsClass(err, reviewprotocol.ClassValueError, reviewprotocol.ClassTypeError, reviewprotocol.ClassReviewResultError) {
			return nil, &reviewprotocol.Error{Class: string(reviewprotocol.ClassReviewExecutionError), Code: string(reviewprotocol.CodeInvalidFinalResult), MustFixDetails: reviewprotocol.MustFixCoordinates(result)}
		}
		return nil, err
	}
	return result, nil
}

// ownedProcess is constructed only after Start succeeds. All group signaling
// and probing is confined to its newly created session ID.
type ownedProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (p *ownedProcess) alive() bool {
	err := syscall.Kill(-p.cmd.Process.Pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
func (p *ownedProcess) stop(grace time.Duration) error {
	return reconcileGroup(func(sig syscall.Signal) error { return syscall.Kill(-p.cmd.Process.Pid, sig) }, p.alive, grace, time.Second)
}

func reconcileGroup(signal func(syscall.Signal) error, alive func() bool, grace, killWait time.Duration) error {
	for _, phase := range []struct {
		signal syscall.Signal
		wait   time.Duration
	}{{syscall.SIGTERM, grace}, {syscall.SIGKILL, killWait}} {
		err := signal(phase.signal)
		if err != nil && !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM) {
			return executionError(reviewprotocol.CodeProcessCleanupUncertain)
		}
		until := time.Now().Add(phase.wait)
		for time.Now().Before(until) {
			if !alive() {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return executionError(reviewprotocol.CodeProcessCleanupUncertain)
}

// The executable checked by the runner must remain the same after Dir changes.
func absoluteProgram(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", &exec.Error{Name: path, Err: exec.ErrDot}
	}
	return path, nil
}

func lookupProgram(name string, search []string) (string, error) {
	if strings.ContainsRune(name, os.PathSeparator) {
		return absoluteProgram(name)
	}
	var denied error
	for _, dir := range search {
		candidate := pathutil.Join(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			if info.Mode()&0111 != 0 {
				return candidate, nil
			}
			denied = syscall.EACCES
		}
	}
	if denied != nil {
		return "", denied
	}
	return "", &os.PathError{Op: "exec", Path: name, Err: os.ErrNotExist}
}

func reviewSearchPath(path string) []string {
	dirs := filepath.SplitList(path)
	absolute := dirs[:0]
	for _, dir := range dirs {
		if filepath.IsAbs(dir) {
			absolute = append(absolute, dir)
		}
	}
	if len(absolute) == 0 {
		return []string{"/usr/bin", "/bin"}
	}
	return absolute
}

func openLogDirectory(worktree, directory string) (*os.Root, error) {
	if !inside(worktree, directory) || filepath.Clean(worktree) == filepath.Clean(directory) {
		return nil, errors.New("review logs must be inside the worktree")
	}
	relative, err := filepath.Rel(worktree, directory)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	parentPath, name := filepath.Dir(relative), filepath.Base(relative)
	if err = root.MkdirAll(parentPath, 0755); err != nil {
		return nil, err
	}
	parent, err := root.OpenRoot(parentPath)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	if err = parent.Mkdir(name, 0700); err != nil {
		return nil, err
	}
	expected, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !expected.IsDir() {
		return nil, errors.New("review log directory was replaced")
	}
	logs, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := logs.Stat(".")
	if err != nil || !os.SameFile(expected, actual) {
		logs.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("review log directory was replaced")
	}
	return logs, nil
}

func (r *Runner) Run(o Options) (result any, err error) {
	findSandbox := systemBubblewrap
	if runtime.GOOS == "darwin" {
		findSandbox = func() string { return systemSandboxTool("/usr/bin/sandbox-exec") }
	}
	return r.run(o, runtime.GOOS, findSandbox)
}

func (r *Runner) run(o Options, platform string, findSandbox func() string) (result any, err error) {
	if !time.Now().Before(o.Deadline) {
		return nil, executionError(reviewprotocol.CodeDeadlineExceeded)
	}
	if o.LookupEnv == nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "model environment lookup is required")
	}
	if !supportedEngine(o.Engine) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "unsupported review engine")
	}
	if o.Engine == "sakana" && (platform != "linux" || o.SakanaHome == nil) {
		return nil, sandboxUnavailable(o.Engine)
	}
	if o.Cancelled == nil {
		o.Cancelled = func() bool { return false }
	}
	if o.OnEvent == nil {
		o.OnEvent = func(*pyjson.Object) error { return nil }
	}
	if o.Grace == 0 {
		o.Grace = 10 * time.Second
	}
	if o.MaxOutputBytes == 0 {
		o.MaxOutputBytes = 100 * 1024 * 1024
	}
	if o.PlanningCompetition && (o.Engine == "codex" || o.Engine == "opencode") {
		o.planning, err = o.competitionScratch()
		if err != nil {
			return nil, sandboxUnavailable(o.Engine)
		}
		defer os.RemoveAll(o.planning.directory)
	}
	var logs *os.Root
	if !o.PlanningCompetition {
		logRoot := o.Worktree
		if o.planning != nil {
			logRoot = o.planning.directory
		}
		logs, err = openLogDirectory(logRoot, o.LogDir)
		if err != nil {
			return nil, fileError(err)
		}
		defer logs.Close()
	}
	argv := append([]string{}, o.Argv...)
	if len(argv) == 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "empty model argv")
	}
	if o.PlanningCompetition && o.Engine == "codex" {
		argv = competitionCodexArgs(argv)
	}
	path, _ := o.LookupEnv("PATH")
	search := reviewSearchPath(path)
	childEnv := []string{runtimeenv.FileKey + "=", "PATH=" + strings.Join(search, string(os.PathListSeparator))}
	needsSandbox := o.Engine != "codex" || o.planning != nil || o.PlanningCompetition
	usesBubblewrap := needsSandbox && platform == "linux"
	usesAgySandbox := o.Engine == "agy" && !usesBubblewrap && o.planning == nil
	for _, name := range environmentNames {
		if usesBubblewrap && name == "TMPDIR" || o.Engine == "sakana" && name == "HOME" || o.planning != nil && name == "CODEX_HOME" {
			continue
		}
		if value, present := o.LookupEnv(name); present {
			childEnv = append(childEnv, name+"="+value)
		}
	}
	scratch := ""
	if needsSandbox {
		prefix := "sushisoup-" + o.Engine + "-"
		if usesBubblewrap {
			scratch, err = linuxScratch(prefix)
			if err != nil {
				return nil, sandboxUnavailable(o.Engine)
			}
		} else if o.planning != nil {
			scratch, err = pathutil.RealPath(o.planning.directory)
			if err != nil {
				return nil, fileError(err)
			}
		} else {
			serviceDir := o.ServiceDir
			if serviceDir == "" {
				serviceDir = o.Worktree
			}
			lookup := func(name string) string { v, _ := o.LookupEnv(name); return v }
			scratch, err = r.Temp.New(lookup, serviceDir, prefix)
			if err != nil {
				return nil, fileError(err)
			}
			defer os.RemoveAll(scratch)
		}
		filtered := childEnv[:0]
		for _, entry := range childEnv {
			if !strings.HasPrefix(entry, "TMPDIR=") {
				filtered = append(filtered, entry)
			}
		}
		childEnv = append(filtered, "TMPDIR="+scratch)
	}
	if o.planning != nil {
		argv = o.planning.childArgs(argv, scratch)
		switch o.Engine {
		case "codex":
			childEnv = append(childEnv, "CODEX_HOME="+filepath.Join(scratch, "codex"))
			for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY"} {
				if value, present := o.LookupEnv(key); present {
					childEnv = append(childEnv, key+"="+value)
				}
			}
		case "opencode":
			for _, dir := range []string{"DATA", "STATE", "CACHE", "CONFIG"} {
				childEnv = append(childEnv, "XDG_"+dir+"_HOME="+scratch+"/"+strings.ToLower(dir))
			}
		}
	}
	switch o.Engine {
	case "agy":
		argv = append(argv, "--log-file", pathutil.Join(scratch, "agy.log"))
	case "sakana":
		childEnv = append(childEnv, "SAKANA_MIDDLEWARE=0")
	case "opencode":
		config := pathutil.Join(scratch, "opencode.json")
		if !usesBubblewrap {
			if e := os.WriteFile(config, []byte(o.opencodeConfig()), 0600); e != nil {
				return nil, fileError(e)
			}
		}
		childEnv = append(childEnv, "OPENCODE_CONFIG="+config, "OPENCODE_DISABLE_PROJECT_CONFIG=1")
	}
	var stdout, stderr io.Writer = io.Discard, io.Discard
	if logs != nil {
		const logFlags = os.O_WRONLY | os.O_CREATE | os.O_EXCL | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
		out, e := logs.OpenFile("stdout.jsonl", logFlags, 0600)
		if e != nil {
			return nil, fileError(e)
		}
		defer out.Close()
		diag, e := logs.OpenFile("stderr.log", logFlags, 0600)
		if e != nil {
			return nil, fileError(e)
		}
		defer diag.Close()
		stdout, stderr = out, diag
	}
	program, e := lookupProgram(argv[0], search)
	if e != nil {
		return nil, fileError(e)
	}
	if needsSandbox {
		argv[0] = program
	}
	var mountFiles []*os.File
	var sandbox *bubblewrapSandbox
	switch {
	case usesBubblewrap:
		home, _ := o.LookupEnv("HOME")
		sandbox, e = prepareBubblewrap(o, argv, scratch, home, search, childEnv, findSandbox())
		if e != nil {
			return nil, e
		}
		defer sandbox.close()
		argv, mountFiles, childEnv = sandbox.argv, sandbox.files, sandbox.env
		program = argv[0]
	case usesAgySandbox:
		argv, err = agySandboxArgv(o, argv, scratch, platform, findSandbox())
		if err != nil {
			return nil, err
		}
		program = argv[0]
	case o.planning != nil || o.PlanningCompetition && o.Engine == "claude":
		argv, err = planningSandboxArgv(o, argv, scratch, platform, findSandbox())
		if err != nil {
			return nil, err
		}
		program = argv[0]
	case needsSandbox:
		argv, err = readOnlyArgv(o, argv, scratch, platform)
		if err != nil {
			return nil, err
		}
		program = argv[0]
	}
	input := []byte(o.Prompt)
	if o.Engine == "agy" {
		input, e = pyjson.Encode(pyjson.O("event", "user", "message", pyjson.O("content", o.Prompt)), pyjson.CompactASCII)
		if e != nil {
			return nil, e
		}
		input = append(input, '\n')
	}
	inR, inW, e := os.Pipe()
	if e != nil {
		return nil, fileError(e)
	}
	defer inR.Close()
	defer inW.Close()
	outR, outW, e := os.Pipe()
	if e != nil {
		return nil, fileError(e)
	}
	defer outR.Close()
	defer outW.Close()
	errR, errW, e := os.Pipe()
	if e != nil {
		return nil, fileError(e)
	}
	defer errR.Close()
	defer errW.Close()
	directory := o.Worktree
	if o.slicePlanning() {
		directory = o.planning.directory
	}
	check := func() error {
		if o.Cancelled() {
			return executionError(reviewprotocol.CodeCancelled)
		}
		if !time.Now().Before(o.Deadline) {
			return executionError(reviewprotocol.CodeDeadlineExceeded)
		}
		return nil
	}
	cmd := &exec.Cmd{Path: program, Args: argv, Dir: directory, Env: childEnv, Stdin: inR, Stdout: outW, Stderr: errW, ExtraFiles: mountFiles, SysProcAttr: &syscall.SysProcAttr{Setsid: true}}
	if sandbox != nil && sandbox.renewClaude != nil {
		sandbox.renewClaude()
		if err := check(); err != nil {
			return nil, err
		}
	}
	startErr := cmd.Start()
	switch {
	case startErr != nil && needsSandbox && (usesBubblewrap || usesAgySandbox || o.planning != nil || o.PlanningCompetition):
		return nil, sandboxUnavailable(o.Engine)
	case startErr != nil:
		return nil, fileError(startErr)
	}
	p := &ownedProcess{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	inR.Close()
	outW.Close()
	errW.Close()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, pyjson.Str(recovered))
		}
		if err != nil {
			if cleanup := p.stop(o.Grace); cleanup != nil {
				err = cleanup
			}
		}
	}()
	if sandbox != nil {
		unavailable := sandboxUnavailable(o.Engine)
		mounts, err := bubblewrapLaunchMounts(outR, o.Deadline)
		if err != nil || !sandbox.launchMasksCurrent(mounts) {
			return nil, unavailable
		}
		if _, err := io.WriteString(inW, "go\n"); err != nil {
			return nil, unavailable
		}
	}
	if (sandbox != nil || usesAgySandbox) && !sandboxReady(outR, o.Deadline, 1) {
		return nil, sandboxUnavailable(o.Engine)
	}
	if o.OnStarted != nil {
		if err = o.OnStarted(cmd.Process.Pid, cmd.Process.Pid); err != nil {
			return nil, err
		}
	}
	// Check before starting the writer, even if a signal arrived while GitHub
	// verification was in progress. Start itself deliberately precedes this.
	if e := check(); e != nil {
		return nil, e
	}
	if usesAgySandbox {
		if _, err := io.WriteString(inW, "go\n"); err != nil {
			return nil, sandboxUnavailable(o.Engine)
		}
	}
	type chunk struct {
		data   []byte
		stderr bool
		err    error
	}
	chunks := make(chan chunk, 2)
	closed := make(chan struct{})
	defer close(closed)
	read := func(pipe *os.File, isErr bool) {
		for {
			buffer := make([]byte, 65536)
			n, e := pipe.Read(buffer)
			if n > 0 {
				select {
				case chunks <- chunk{data: buffer[:n], stderr: isErr}:
				case <-closed:
					return
				}
			}
			if e != nil {
				select {
				case chunks <- chunk{stderr: isErr, err: e}:
				case <-closed:
				}
				return
			}
		}
	}
	go read(outR, false)
	go read(errR, true)
	written := make(chan error, 1)
	go func() {
		pending := input
		for len(pending) > 0 {
			if e := check(); e != nil {
				written <- e
				return
			}
			end := len(pending)
			if end > 65536 {
				end = 65536
			}
			n, e := inW.Write(pending[:end])
			if errors.Is(e, syscall.EPIPE) {
				break
			}
			if e != nil {
				written <- e
				return
			}
			pending = pending[n:]
		}
		inW.Close()
		written <- nil
	}()
	parser := eventResult{engine: o.Engine, validate: o.Validate, onUsage: o.OnUsage, strictJSON: o.planning != nil}
	line := []byte{}
	total := int64(0)
	eof := 0
	stdinDone := false
	exited := false
	done := p.done
	timer := time.NewTicker(50 * time.Millisecond)
	defer timer.Stop()
	for !stdinDone || eof < 2 || !exited {
		if e := check(); e != nil {
			return nil, e
		}
		select {
		case e := <-written:
			if e != nil {
				var typed *reviewprotocol.Error
				if errors.As(e, &typed) {
					return nil, e
				}
				return nil, fileError(e)
			}
			stdinDone = true
			written = nil
		case <-done:
			exited = true
			done = nil
		case <-timer.C:
		case c := <-chunks:
			if c.err != nil {
				if !errors.Is(c.err, io.EOF) {
					return nil, fileError(c.err)
				}
				eof++
				continue
			}
			total += int64(len(c.data))
			if total > o.MaxOutputBytes {
				return nil, executionError(reviewprotocol.CodeOutputLimitExceeded)
			}
			log := stdout
			if c.stderr {
				log = stderr
			}
			if _, e := log.Write(c.data); e != nil {
				return nil, fileError(e)
			}
			if !c.stderr {
				line = append(line, c.data...)
				for {
					at := bytes.IndexByte(line, '\n')
					if at < 0 {
						break
					}
					record := line[:at]
					line = line[at+1:]
					if len(pytext.StripBytes(record)) > 0 {
						event, e := parser.accept(record)
						if e != nil {
							return nil, e
						}
						if e = o.OnEvent(event); e != nil {
							return nil, e
						}
					}
				}
				if len(line) > 2*1024*1024 {
					return nil, executionError(reviewprotocol.CodeEventLimitExceeded)
				}
			}
		}
	}
	if len(pytext.StripBytes(line)) > 0 {
		return nil, executionError(reviewprotocol.CodeTruncatedStream)
	}
	groupAlive := p.alive()
	if usesBubblewrap {
		// Bubblewrap reports the model's exit before its namespace init is reaped.
		// Allow that teardown to finish before treating the group as leaked.
		until := time.Now().Add(100 * time.Millisecond)
		for groupAlive && time.Now().Before(until) {
			time.Sleep(10 * time.Millisecond)
			groupAlive = p.alive()
		}
	}
	if groupAlive {
		return nil, executionError(reviewprotocol.CodeDescendantsRemaining)
	}
	return parser.finish(cmd.ProcessState.ExitCode())
}

// Read the launch shell's readiness byte from inside the sandbox.
func sandboxReady(pipe *os.File, deadline time.Time, expected byte) bool {
	if err := pipe.SetReadDeadline(time.Now().Add(min(time.Until(deadline), bubblewrapSetupTimeout))); err != nil {
		return false
	}
	var ready [1]byte
	_, err := io.ReadFull(pipe, ready[:])
	return err == nil && ready[0] == expected && pipe.SetReadDeadline(time.Time{}) == nil
}

func bubblewrapLaunchMounts(pipe *os.File, deadline time.Time) (map[string]hostMount, error) {
	if !sandboxReady(pipe, deadline, 2) {
		return nil, errors.New("sandbox mount report did not start")
	}
	if err := pipe.SetReadDeadline(time.Now().Add(min(time.Until(deadline), bubblewrapSetupTimeout))); err != nil {
		return nil, err
	}
	defer pipe.SetReadDeadline(time.Time{})
	const maxMountReport = 8 << 20
	reader := bufio.NewReader(io.LimitReader(pipe, maxMountReport))
	report, err := reader.ReadString(0)
	if err != nil || reader.Buffered() != 0 {
		return nil, errors.New("invalid sandbox mount report")
	}
	return parseHostMounts(report[:len(report)-1])
}

func readOnlyArgv(o Options, argv []string, scratch, platform string) ([]string, error) {
	info, err := os.Stat("/usr/bin/sandbox-exec")
	available := err == nil && info.Mode().IsRegular()
	if o.Engine == "opencode" {
		home, _ := o.LookupEnv("HOME")
		return opencodeSandboxArgv(argv, scratch, home, platform, available)
	}
	return SandboxArgv(argv, scratch, platform, available, os.Getuid())
}

func systemBubblewrap() string {
	return systemSandboxTool("/usr/bin/bwrap", "/bin/bwrap")
}

func systemUnshare() string {
	return systemSandboxTool("/usr/bin/unshare", "/bin/unshare")
}

// MissingLinuxSandboxTools reports which system binaries the review runner cannot resolve.
func MissingLinuxSandboxTools() []string {
	var missing []string
	if systemUnshare() == "" {
		missing = append(missing, "unshare")
	}
	if systemBubblewrap() == "" {
		missing = append(missing, "bwrap")
	}
	return missing
}

func systemSandboxTool(paths ...string) string {
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 {
			return path
		}
	}
	return ""
}

func privateMountArgv(unshare string, argv []string) []string {
	return append([]string{unshare, "--user", "--map-current-user", "--mount", "--propagation", "private", "--"}, argv...)
}

type bubblewrapSandbox struct {
	argv               []string
	env                []string
	binds              []sandboxBind
	files              []*os.File
	sources            []*os.File
	launchMasksCurrent func(map[string]hostMount) bool
	renewClaude        func()
}

func (s *bubblewrapSandbox) close() {
	for _, file := range s.sources {
		_ = file.Close()
	}
}

type sandboxBind struct {
	start, end int
	dest       string
	readOnly   bool
}

func (s *bubblewrapSandbox) bind(option string, file *os.File, dest string) {
	// bwrap verifies the mounted device and inode against the inherited fd.
	start := len(s.argv)
	s.argv = append(s.argv, option, strconv.Itoa(3+len(s.files)), dest)
	s.binds = append(s.binds, sandboxBind{start, len(s.argv), dest, option == "--ro-bind-fd"})
	s.files = append(s.files, file)
}

func prepareBubblewrap(o Options, argv []string, scratch, home string, search, env []string, bwrap string) (_ *bubblewrapSandbox, setupErr error) {
	unavailable := sandboxUnavailable(o.Engine)
	if bwrap == "" {
		return nil, unavailable
	}
	var unshare string
	if runtime.GOOS == "linux" {
		unshare = systemUnshare()
		if unshare == "" {
			return nil, unavailable
		}
	}
	worktree, err := sandboxMountSource(o.Worktree, true)
	if err != nil {
		return nil, unavailable
	}
	var gitDirs []string
	if !o.slicePlanning() {
		gitDirs, err = linkedGitDirs(worktree)
		if err != nil {
			return nil, unavailable
		}
	}
	program, err := sandboxMountSource(argv[0], false)
	if err != nil {
		return nil, unavailable
	}
	launchProgram := program
	if o.planning != nil {
		// A provider shim may dispatch by its invocation name. Keep the
		// resolved executable for mount checks and use the selected alias to run it.
		launchProgram = argv[0]
	}

	modelHome := home
	if home != "" && !filepath.IsAbs(home) {
		modelHome = pathutil.Join(worktree, home)
	}
	declaredHome := modelHome
	var writable []string
	var additionalMaskHomes []string
	switch o.Engine {
	case "opencode":
		if o.planning != nil {
			break
		}
		declaredHome = home
		if !filepath.IsAbs(home) && home != "" && filepath.IsAbs(o.ServiceDir) {
			declaredHome = pathutil.Join(o.ServiceDir, home)
		}
		modelHome, err = resolveSandboxDirectory(declaredHome, worktree)
		if err != nil {
			return nil, unavailable
		}
		writable = opencodeDirectories(modelHome)
	case "sakana":
		ownerHome, err := o.SakanaHome()
		if err != nil {
			return nil, unavailable
		}
		modelHome, err = resolveSandboxDirectory(ownerHome, worktree)
		if err != nil {
			return nil, unavailable
		}
		config := filepath.Join(modelHome, ".sakana")
		if _, err = resolveSandboxDirectory(config, worktree); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, unavailable
		}
		declaredHome = modelHome
		additionalMaskHomes = append(additionalMaskHomes, modelHome)
		env = append(env, "HOME="+modelHome)
	}
	sandbox := &bubblewrapSandbox{argv: []string{bwrap, "--unshare-user"}, env: slices.Clone(env)}
	// Codex creates a nested namespace for its native read-only command
	// sandbox. The outer sandbox still verifies its own mounts and masks.
	if !o.PlanningCompetition || o.Engine != "codex" {
		sandbox.argv = append(sandbox.argv, "--disable-userns")
	}
	sandbox.argv = append(sandbox.argv, "--unshare-pid", "--die-with-parent", "--ro-bind", "/", "/")
	rootEnd := len(sandbox.argv)
	sandbox.argv = append(sandbox.argv, "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp")
	defer func() {
		if setupErr != nil {
			sandbox.close()
		}
	}()
	if o.Engine == "opencode" {
		for i, entry := range sandbox.env {
			if strings.HasPrefix(entry, "HOME=") {
				sandbox.env[i] = "HOME=" + modelHome
			}
		}
	}
	// Restore only declared paths masked by the private /tmp, using their
	// resolved names and any masked aliases.
	reviewPaths := map[string]string{}
	addReviewPath := func(path, resolved string) {
		reviewPaths[resolved] = resolved
		reviewPaths[filepath.Clean(path)] = resolved
	}
	if !o.slicePlanning() {
		addReviewPath(o.Worktree, worktree)
	}
	addReviewPath(argv[0], program)
	resolvedGitDirs := make([]string, 0, len(gitDirs))
	for _, path := range gitDirs {
		resolved, err := sandboxMountSource(path, true)
		if err != nil {
			return nil, unavailable
		}
		addReviewPath(path, resolved)
		resolvedGitDirs = append(resolvedGitDirs, resolved)
	}
	var resolvedHome string
	if modelHome != "" {
		resolvedHome, err = sandboxMountSource(modelHome, true)
		if err == nil {
			addReviewPath(resolvedHome, resolvedHome)
			// Spellings with ".." are checked as declared. A cleaned
			// destination could otherwise expose an unrelated directory.
			if !slices.Contains(strings.Split(declaredHome, "/"), "..") {
				addReviewPath(declaredHome, resolvedHome)
			}
		}
	}
	var configSource, configuredPath string
	config, _ := o.LookupEnv("CLAUDE_CONFIG_DIR")
	explicitConfig := config != ""
	if o.Engine == "claude" && (explicitConfig || modelHome != "" && (!o.slicePlanning() || filepath.IsAbs(home))) {
		if !explicitConfig {
			config = pathutil.Join(modelHome, ".claude")
		}
		if !filepath.IsAbs(config) {
			config = filepath.Join(worktree, config)
		}
		resolved, err := sandboxMountSource(config, true)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if explicitConfig {
				configuredPath = config
			}
		case err == nil && !inside(resolved, "/tmp"):
			configuredPath, configSource = config, resolved
			addReviewPath(config, resolved)
		case explicitConfig:
			return nil, unavailable
		}
	}

	requiredIdentityPaths := append(slices.Clone(writable), declaredHome, configuredPath)
	if !o.slicePlanning() {
		requiredIdentityPaths = append(requiredIdentityPaths, ".")
	}
	for path := range reviewPaths {
		requiredIdentityPaths = append(requiredIdentityPaths, path)
	}
	for _, path := range search {
		// Like executable lookup, ignore entries that cannot supply a program.
		if resolved, err := sandboxMountSource(path, true); err == nil {
			addReviewPath(path, resolved)
		}
	}

	hostTmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return nil, unavailable
	}
	tmpFD, err := openSandboxMountSource(hostTmp, true)
	if err != nil {
		return nil, unavailable
	}
	sandbox.sources = append(sandbox.sources, tmpFD)
	var tmpInfo unix.Stat_t
	if err := unix.Fstat(int(tmpFD.Fd()), &tmpInfo); err != nil {
		return nil, unavailable
	}
	hostTmpID := fmt.Sprintf("%d:%d", tmpInfo.Dev, tmpInfo.Ino)
	pinSource := func(source string, directoryOnly bool) (*os.File, error) {
		file, err := openSandboxMountSource(source, directoryOnly)
		if err != nil {
			return nil, err
		}
		sandbox.sources = append(sandbox.sources, file)
		var info unix.Stat_t
		if err := unix.Fstat(int(file.Fd()), &info); err != nil {
			return nil, err
		}
		if inside(source, "/tmp") || inside(source, hostTmp) || info.Dev == tmpInfo.Dev && info.Ino == tmpInfo.Ino ||
			info.Mode&unix.S_IFMT != unix.S_IFDIR && info.Mode&unix.S_IFMT != unix.S_IFREG {
			return nil, unavailable
		}
		return file, nil
	}

	destinations := make([]string, 0, len(reviewPaths))
	for dest := range reviewPaths {
		destinations = append(destinations, dest)
	}
	slices.Sort(destinations) // Mount parents before their children.
	mounts := make(map[string]*os.File)
	readOnly := make(map[string]*os.File)
	validated := make(map[string]bool)
	for _, dest := range destinations {
		source := reviewPaths[dest]
		if !inside("/tmp", dest) {
			if !validated[source] {
				var info unix.Stat_t
				if err := unix.Stat(source, &info); err != nil || info.Dev == tmpInfo.Dev && info.Ino == tmpInfo.Ino {
					return nil, unavailable
				}
				validated[source] = true
			}
			continue
		}
		file := readOnly[source]
		if file == nil {
			file, err = pinSource(source, false)
			if err != nil {
				return nil, unavailable
			}
			readOnly[source] = file
			validated[source] = true
		}
		sandbox.bind("--ro-bind-fd", file, dest)
		mounts[dest] = file
	}

	var configFD *os.File
	var configPath string
	if configSource != "" {
		configFD = readOnly[configSource]
		if configFD == nil {
			configFD, err = pinSource(configSource, true)
			if err != nil {
				return nil, unavailable
			}
		}
		configPath = configSource
		sandbox.renewClaude = func() { renewClaude(o, configFD, configuredPath, argv[0], launchProgram, worktree, sandbox.env) }
	}
	if explicitConfig && configuredPath != "" {
		// Keep the provider's config path independent of the host pathname,
		// including when the configured directory is initially absent.
		configPath = scratch + "-claude-config"
		if configFD == nil {
			sandbox.argv = append(sandbox.argv, "--perms", "0500", "--tmpfs", configPath, "--remount-ro", configPath)
			configPath = filepath.Join(configPath, "absent")
		}
		for i, entry := range sandbox.env {
			if strings.HasPrefix(entry, "CLAUDE_CONFIG_DIR=") {
				sandbox.env[i] = "CLAUDE_CONFIG_DIR=" + configPath
			}
		}
	}
	if configFD != nil && mounts[configPath] == nil {
		sandbox.bind("--ro-bind-fd", configFD, configPath)
		mounts[configPath] = configFD
	}

	writableMounts := make(map[string]*os.File)
	var writeHome *os.File
	var writeProtected []*os.File
	writeTrees := append([]string{worktree}, resolvedGitDirs...)
	for _, path := range writable {
		resolved, err := resolveSandboxDirectory(path, worktree)
		if err != nil || inside(resolved, "/tmp") || inside(resolved, worktree) || inside(resolved, program) {
			return nil, unavailable
		}
		if inside(worktree, resolved) || inside(resolved, resolvedHome) {
			return nil, unavailable
		}
		for _, gitDir := range resolvedGitDirs {
			if inside(resolved, gitDir) || inside(gitDir, resolved) {
				return nil, unavailable
			}
		}
		dir, err := pinSource(resolved, true)
		if err != nil {
			return nil, unavailable
		}
		sandbox.bind("--bind-fd", dir, resolved)
		mounts[resolved] = dir
		writableMounts[resolved] = dir
	}
	if len(writableMounts) != 0 && runtime.GOOS == "linux" {
		writeHome, err = pinSource(resolvedHome, true)
		if err != nil {
			return nil, unavailable
		}
		for _, path := range append(slices.Clone(writeTrees), program) {
			file := readOnly[path]
			if file == nil {
				file, err = pinSource(path, false)
				if err != nil {
					return nil, unavailable
				}
			}
			writeProtected = append(writeProtected, file)
		}
	}
	sandbox.argv = append(sandbox.argv, "--perms", "0700", "--dir", scratch)
	probeFiles := slices.Clone(sandbox.files)
	if o.Engine == "opencode" {
		// Bubblewrap reads the config once per namespace. It never needs a
		// host scratch file or an open writable descriptor.
		probeConfig, err := sandboxConfigPipe(o.opencodeConfig())
		if err != nil {
			return nil, unavailable
		}
		defer probeConfig.Close()
		launchConfig, err := sandboxConfigPipe(o.opencodeConfig())
		if err != nil {
			return nil, unavailable
		}
		sandbox.sources = append(sandbox.sources, launchConfig)
		sandbox.argv = append(sandbox.argv, "--perms", "0600", "--ro-bind-data", strconv.Itoa(3+len(sandbox.files)), filepath.Join(scratch, "opencode.json"))
		sandbox.files = append(sandbox.files, launchConfig)
		probeFiles = append(probeFiles, probeConfig)
	}
	_, hasHome := o.LookupEnv("HOME")
	explicitEnv, _ := o.LookupEnv(runtimeenv.FileKey)
	rawCandidates, err := runtimeEnvCandidates(o, home, hasHome, explicitEnv, additionalMaskHomes...)
	if err != nil {
		return nil, unavailable
	}
	privateDirs, privateFiles, err := o.competitionCredentialPaths()
	if err != nil {
		return nil, unavailable
	}
	credentialDirs, err := pinCredentialDirectories(privateDirs)
	sandbox.sources = append(sandbox.sources, credentialDirs...)
	if err != nil {
		return nil, unavailable
	}
	rawCandidates = append(rawCandidates, privateFiles...)
	secretFiles, candidates, err := runtimeMaskInputs(rawCandidates, mounts)
	sandbox.sources = append(sandbox.sources, secretFiles...)
	if err != nil {
		return nil, unavailable
	}
	var loadedEnv *os.File
	if identity := o.RuntimeEnvFile; identity != nil {
		loadedEnv, err = pinLoadedRuntimeEnv(identity)
		if err != nil {
			return nil, unavailable
		}
		sandbox.sources = append(sandbox.sources, loadedEnv)
		secretFiles = append(secretFiles, loadedEnv)
		rawCandidates = append(rawCandidates, identity.Path)
	}
	writeProtected = append(writeProtected, secretFiles...)
	type mountLayout struct {
		masks, aliases map[string][]string
		backings       map[string]mountFilePath
		tmp            mountFilePath
		tmpTrees       map[mountFilePath]struct{}
	}
	buildLayout := func(hostMounts map[string]hostMount) (mountLayout, error) {
		if loadedEnv != nil && !singleRuntimeEnvLink(loadedEnv) {
			return mountLayout{}, unavailable
		}
		var backings map[string]mountFilePath
		var tmp mountFilePath
		if len(hostMounts) != 0 {
			var err error
			tmp, err = descriptorMountLocation(tmpFD, hostMounts)
			if err != nil {
				return mountLayout{}, err
			}
		}
		if writeHome != nil {
			var ok bool
			backings, ok = authorizedWritableBackings(hostMounts, writableMounts, writeHome, tmp, writeProtected, writeTrees)
			if !ok {
				return mountLayout{}, unavailable
			}
		}
		for path := range writableMounts {
			for _, mount := range hostMounts {
				if mount.point != path && inside(path, mount.point) {
					return mountLayout{}, unavailable
				}
			}
		}
		masks, err := runtimeMaskPaths(secretFiles, mounts, hostMounts)
		if err != nil {
			return mountLayout{}, err
		}
		tmpTrees := hostTmpBackings(tmp, hostMounts)
		dirViews, fileViews, err := hostTmpMountAliases(tmpTrees, hostMounts)
		if err != nil {
			return mountLayout{}, err
		}
		fileMasks, err := projectTmpAliases(fileViews, mounts)
		if err != nil {
			return mountLayout{}, err
		}
		for layer, paths := range fileMasks {
			merged := append(masks[layer], paths...)
			slices.Sort(merged)
			masks[layer] = slices.Compact(merged)
		}
		inaccessible, err := inaccessibleWritableMountParents(hostMounts)
		if err != nil {
			return mountLayout{}, err
		}
		dirMasks, err := projectTmpAliases(append(dirViews, inaccessible...), mounts)
		if err != nil {
			return mountLayout{}, err
		}
		if len(credentialDirs) != 0 {
			views, err := credentialDirectoryMasks(credentialDirs, hostMounts)
			if err != nil {
				return mountLayout{}, err
			}
			projections, err := projectMountPaths(views, mounts)
			if err != nil {
				return mountLayout{}, err
			}
			for layer, paths := range projections {
				dirMasks[layer] = mergeDirectoryMasks(dirMasks[layer], paths)
			}
		}
		return mountLayout{masks: masks, aliases: dirMasks, backings: backings, tmp: tmp, tmpTrees: tmpTrees}, nil
	}
	mountArgs := func(masks, aliases map[string][]string, launchInputs bool) ([]string, sandboxMountPlan, error) {
		plan := sandboxMountPlan{
			pinned: make(map[string]*os.File),
			masks:  make(map[string]bool),
			tmpfs:  map[string]bool{"/tmp": false},
		}
		if configFD == nil && configPath != "" {
			plan.tmpfs[filepath.Dir(configPath)] = true
		}
		if o.Engine == "opencode" {
			plan.configFile = filepath.Join(scratch, "opencode.json")
		}
		var args []string
		apply := func(layer string) {
			for _, path := range masks[layer] {
				args = append(args, "--ro-bind", "/dev/null", path)
				plan.masks[path] = true
			}
			for _, path := range aliases[layer] {
				args = append(args, "--tmpfs", path, "--remount-ro", path)
				plan.tmpfs[path] = true
			}
		}
		args = append(args, sandbox.argv[:rootEnd]...)
		apply("/")
		end := rootEnd
		var parents []string
		for _, bind := range sandbox.binds {
			args = append(args, sandbox.argv[end:bind.start]...)
			end = bind.end
			if bind.readOnly {
				redundant, err := redundantDirectoryBind(bind.dest, parents, mounts)
				if err != nil {
					return nil, sandboxMountPlan{}, err
				}
				if redundant && bind.dest != configPath {
					continue
				}
				parents = append(parents, bind.dest)
			}
			args = append(args, sandbox.argv[bind.start:bind.end]...)
			plan.pinned[bind.dest] = mounts[bind.dest]
			apply(bind.dest)
		}
		args = append(args, sandbox.argv[end:]...)
		cwd := worktree
		if o.slicePlanning() {
			cwd = scratch
		}
		if o.planning != nil {
			if o.Engine == "codex" {
				args = append(args, "--perms", "0700", "--dir", filepath.Join(scratch, "codex"))
			}
			if launchInputs {
				for _, input := range o.planning.inputs {
					file, err := os.Open(filepath.Join(o.planning.directory, input))
					if err != nil {
						return nil, sandboxMountPlan{}, err
					}
					sandbox.sources = append(sandbox.sources, file)
					args = append(args, "--perms", "0600", "--file", strconv.Itoa(3+len(sandbox.files)), filepath.Join(scratch, input))
					sandbox.files = append(sandbox.files, file)
				}
			}
		}
		return append(args, "--chdir", cwd, "--"), plan, nil
	}

	identityPaths := append(slices.Clone(requiredIdentityPaths), search...)
	slices.Sort(identityPaths)
	identityPaths = slices.Compact(identityPaths)

	readDirs := slices.Clone(gitDirs)
	if o.Engine == "sakana" {
		readDirs = append(readDirs, modelHome)
	}
	if configFD != nil {
		readDirs = append(readDirs, configPath)
	}
	var gitFiles []string
	if len(gitDirs) != 0 {
		readDirs = append(readDirs, pathutil.Join(gitDirs[len(gitDirs)-1], "objects"))
		gitFiles = append(gitFiles, ".git", pathutil.Join(gitDirs[0], "HEAD"))
		if len(gitDirs) > 1 {
			gitFiles = append(gitFiles, pathutil.Join(gitDirs[0], "commondir"))
		}
	}
	accessArgs := func(phase string, masks map[string][]string) []string {
		private := slices.Clone(candidates)
		for _, paths := range masks {
			private = append(private, paths...)
		}
		slices.Sort(private)
		private = slices.Compact(private)
		args := []string{"/bin/sh", "-c", bubblewrapAccessCheck, phase, scratch, hostTmpID, configuredPath}
		for _, paths := range [][]string{readDirs, gitFiles, writable, identityPaths, private} {
			args = append(args, strconv.Itoa(len(paths)))
			args = append(args, paths...)
		}
		return append(args, launchProgram)
	}
	hostMounts, err := readHostMounts()
	if err != nil {
		return nil, unavailable
	}
	preflight, err := buildLayout(hostMounts)
	if err != nil {
		return nil, unavailable
	}
	preflightArgs, _, err := mountArgs(preflight.masks, preflight.aliases, false)
	if err != nil {
		return nil, unavailable
	}

	ctx, cancel := context.WithTimeout(context.Background(), min(time.Until(o.Deadline), bubblewrapSetupTimeout))
	defer cancel()
	probe := append(preflightArgs, accessArgs("sandbox-preflight", preflight.masks)...)
	if unshare != "" {
		probe = privateMountArgv(unshare, probe)
	}
	cmd := exec.CommandContext(ctx, probe[0], probe[1:]...)
	cmd.Dir = o.Worktree
	cmd.Env = sandbox.env
	cmd.ExtraFiles = probeFiles
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Run() != nil {
		return nil, unavailable
	}
	hostMounts, err = readHostMounts()
	if err != nil {
		return nil, unavailable
	}
	launch, err := buildLayout(hostMounts)
	if err != nil {
		return nil, unavailable
	}
	launchArgs, plan, err := mountArgs(launch.masks, launch.aliases, true)
	if err != nil {
		return nil, unavailable
	}
	expectedMounts, err := plan.expectedBackings(hostMounts)
	if err != nil {
		return nil, unavailable
	}
	sandbox.launchMasksCurrent = func(effectiveMounts map[string]hostMount) bool {
		hostMounts, err := readHostMounts()
		if err != nil {
			return false
		}
		currentLayout, err := buildLayout(hostMounts)
		if err != nil || !maps.EqualFunc(currentLayout.masks, launch.masks, slices.Equal) ||
			!maps.EqualFunc(currentLayout.aliases, launch.aliases, slices.Equal) || !maps.Equal(currentLayout.backings, launch.backings) {
			return false
		}
		hidden := append(slices.Clone(secretFiles), credentialDirs...)
		if currentLayout.tmp != launch.tmp || !maps.Equal(currentLayout.tmpTrees, launch.tmpTrees) ||
			!sandboxMountReportSafe(effectiveMounts, hostMounts, expectedMounts, plan, launch.backings, writeTrees,
				launch.tmp, launch.tmpTrees, hidden) {
			return false
		}
		if !sandboxPathIdentitiesClear(worktree, &tmpInfo, requiredIdentityPaths, search) {
			return false
		}
		if launchProgram != program {
			current, err := sandboxMountSource(launchProgram, false)
			if err != nil || current != program {
				return false
			}
		}
		if configuredPath != "" {
			current, err := os.Stat(configuredPath)
			if configFD == nil {
				if !errors.Is(err, os.ErrNotExist) {
					return false
				}
			} else {
				pinned, statErr := configFD.Stat()
				if err != nil || statErr != nil || !os.SameFile(current, pinned) {
					return false
				}
			}
		}
		current, err := runtimeEnvCandidates(o, home, hasHome, explicitEnv, additionalMaskHomes...)
		if err != nil {
			return false
		}
		dirs, files, err := o.competitionCredentialPaths()
		if err != nil || !slices.Equal(dirs, privateDirs) || !slices.Equal(files, privateFiles) {
			return false
		}
		if !credentialDirectoriesCurrent(dirs, credentialDirs) {
			return false
		}
		current = append(current, rawCandidates...)
		slices.Sort(current)
		return runtimeMaskInputsCurrent(slices.Compact(current), mounts, secretFiles)
	}
	sandbox.argv = append(launchArgs, accessArgs("sandbox-launch", launch.masks)...)
	sandbox.argv = append(sandbox.argv, argv[1:]...)
	if unshare != "" {
		sandbox.argv = privateMountArgv(unshare, sandbox.argv)
	}
	return sandbox, nil
}

func sandboxPathIdentitiesClear(worktree string, tmp *unix.Stat_t, required, search []string) bool {
	for group, paths := range [][]string{required, search} {
		for _, path := range paths {
			if path == "" {
				continue
			}
			if !filepath.IsAbs(path) {
				path = pathutil.Join(worktree, path)
			}
			var info unix.Stat_t
			err := unix.Stat(path, &info)
			if err == nil && info.Dev == tmp.Dev && info.Ino == tmp.Ino {
				return false
			}
			if group == 0 && err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOTDIR) {
				return false
			}
		}
	}
	return true
}

const bubblewrapAccessCheck = `
	scratch=$1 host_tmp=$2 config=$3
	shift 3
	check_access() {
		argc=$#
		private_tmp=$(/usr/bin/stat -Lc '%d:%i' -- /tmp) || exit 1
		if [ -n "$config" ] && [ -e "$config" ]; then
			[ -d "$config" ] && [ -r "$config" ] && [ -x "$config" ] || exit 1
		fi
		[ -d "$scratch" ] && [ ! -L "$scratch" ] && [ -w "$scratch" ] && [ -x "$scratch" ] || exit 1
		[ -r . ] && [ -x . ] || exit 1
		count=$1
		shift
		while [ "$count" -gt 0 ]; do
			count=$((count - 1))
			[ -d "$1" ] && [ -r "$1" ] && [ -x "$1" ] || exit 1
			shift
		done
		count=$1
		shift
		while [ "$count" -gt 0 ]; do
			count=$((count - 1))
			[ -f "$1" ] && [ -r "$1" ] || exit 1
			shift
		done
		count=$1
		shift
		while [ "$count" -gt 0 ]; do
			count=$((count - 1))
			[ -d "$1" ] && [ -w "$1" ] && [ -x "$1" ] || exit 1
			shift
		done
		count=$1
		shift
		while [ "$count" -gt 0 ]; do
			count=$((count - 1))
			if [ -n "$1" ] && [ -d "$1" ]; then
				identity=$(/usr/bin/stat -Lc '%d:%i' -- "$1") || exit 1
				[ "$identity" != "$host_tmp" ] && [ "$identity" != "$private_tmp" ] || exit 1
			fi
			shift
		done
		count=$1
		shift
		while [ "$count" -gt 0 ]; do
			count=$((count - 1))
			[ ! -e "$1" ] || [ -c "$1" ] || exit 1
			shift
		done
		[ -f "$1" ] && [ -x "$1" ] || exit 1
		access_args=$((argc - $#))
	}
	check_access "$@"
	[ "$0" = sandbox-preflight ] && exit 0
	printf '\002' && /bin/cat /proc/self/mountinfo && printf '\000' || exit 1
	IFS= read -r approval && [ "$approval" = go ] || exit 1
	check_access "$@"
	shift "$access_args"
	printf '\001' && exec "$@"
`

func (o Options) opencodeConfig() string {
	if o.slicePlanning() {
		return opencodePlanningConfig
	}
	return opencodeReviewConfig
}

func sandboxConfigPipe(config string) (*os.File, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	// The fixed config fits in the pipe before bubblewrap starts reading.
	_, writeErr := io.WriteString(writer, config)
	if err := errors.Join(writeErr, writer.Close()); err != nil {
		_ = reader.Close()
		return nil, err
	}
	return reader, nil
}

// Open the canonical source without following a replacement symlink in any
// component. Keep the fd open across both bubblewrap invocations.
func openSandboxMountSource(path string, directoryOnly bool) (*os.File, error) {
	const flags = sandboxDirectoryAccess | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	fd, err := unix.Open("/", flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	for i, component := range parts {
		openFlags := flags
		if directoryOnly || i < len(parts)-1 {
			openFlags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, component, openFlags, 0)
		_ = unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), path), nil
}

// Bubblewrap creates this directory in its private /tmp. Its name is never
// resolved on the host.
func linuxScratch(prefix string) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return filepath.Join("/tmp", prefix+hex.EncodeToString(random[:])), nil
}

func runtimeEnvCandidates(o Options, home string, hasHome bool, explicit string, additionalHomes ...string) ([]string, error) {
	home, err := runtimeenv.PythonHome(home, hasHome, runtimeenv.AccountHome)
	if err != nil {
		return nil, err
	}
	serviceDir := o.ServiceDir
	if serviceDir == "" {
		serviceDir = o.Worktree
	}
	files := []string{explicit}
	for _, dir := range append([]string{home}, additionalHomes...) {
		files = append(files, pathutil.Join(dir, ".config/sushisoup/env"))
		// Mask credentials left from a cutover even though the loader no longer reads them.
		files = append(files, pathutil.Join(dir, ".config/u-agents/env"))
	}
	var paths []string
	for _, file := range files {
		if file == "" {
			continue
		}
		for _, base := range []string{serviceDir, o.Worktree} {
			path := pathutil.Join(base, file)
			lexical, err := filepath.Abs(path)
			if err != nil {
				return nil, err
			}
			resolved, err := pathutil.RealPath(path)
			if err != nil {
				return nil, err
			}
			paths = append(paths, lexical, resolved)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// Pin existing candidates so rename does not change which file is masked.
func runtimeMaskInputs(raw []string, mounts map[string]*os.File) (files []*os.File, candidates []string, err error) {
	for _, path := range raw {
		candidates = append(candidates, path)
		resolved, err := sandboxMountSource(path, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return files, nil, err
		}
		candidates = append(candidates, resolved)
		file, err := openSandboxMountSource(resolved, false)
		if err != nil {
			return files, nil, err
		}
		files = append(files, file)
		if err := requireRegularRuntimeFile(file); err != nil {
			return files, nil, err
		}
	}

	// Check explicitly configured aliases through their pinned sources.
	for _, candidate := range slices.Clone(candidates) {
		for dest, file := range mounts {
			if relative, ok := relativeWithin(dest, candidate); ok {
				candidates = append(candidates, filepath.Join(file.Name(), relative))
			}
		}
	}
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)
	checks := slices.Clone(candidates)
	for dest, root := range mounts {
		for _, candidate := range candidates {
			relative, ok := relativeWithin(root.Name(), candidate)
			if !ok {
				continue
			}
			checks = append(checks, filepath.Join(dest, relative))
			if relative == "." {
				if err := requireRegularRuntimeFile(root); err != nil {
					return files, nil, err
				}
				fd, err := unix.FcntlInt(root.Fd(), unix.F_DUPFD_CLOEXEC, 0)
				if err != nil {
					return files, nil, err
				}
				files = append(files, os.NewFile(uintptr(fd), root.Name()))
				continue
			}
			fd, err := unix.Openat(int(root.Fd()), relative, sandboxDirectoryAccess|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
				continue
			}
			if err != nil {
				return files, nil, err
			}
			file := os.NewFile(uintptr(fd), candidate)
			files = append(files, file)
			if err := requireRegularRuntimeFile(file); err != nil {
				return files, nil, err
			}
		}
	}
	slices.Sort(checks)
	return files, slices.Compact(checks), nil
}

func runtimeMaskInputsCurrent(raw []string, mounts map[string]*os.File, tracked []*os.File) bool {
	current, _, err := runtimeMaskInputs(raw, mounts)
	defer func() {
		for _, file := range current {
			_ = file.Close()
		}
	}()
	if err != nil {
		return false
	}
	known := make(map[string]os.FileInfo, len(tracked))
	for _, file := range tracked {
		path, err := descriptorPath(file)
		if err != nil {
			return false
		}
		info, err := file.Stat()
		if err != nil {
			return false
		}
		known[path] = info
	}
	for _, file := range current {
		path, err := descriptorPath(file)
		if err != nil {
			return false
		}
		info, err := file.Stat()
		if err != nil || !os.SameFile(info, known[path]) {
			return false
		}
	}
	return true
}

func pinLoadedRuntimeEnv(identity *runtimeenv.FileIdentity) (_ *os.File, err error) {
	if !filepath.IsAbs(identity.Path) || identity.Info == nil {
		return nil, errors.New("missing loaded runtime environment file identity")
	}
	file, err := openSandboxMountSource(identity.Path, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	path, err := descriptorPath(file)
	if err != nil {
		return nil, err
	}
	if path != identity.Path || !info.Mode().IsRegular() || !os.SameFile(info, identity.Info) || !singleRuntimeEnvLink(file) {
		return nil, errors.New("loaded runtime environment file could not be masked")
	}
	return file, nil
}

func singleRuntimeEnvLink(file *os.File) bool {
	var info unix.Stat_t
	return unix.Fstat(int(file.Fd()), &info) == nil && info.Nlink == 1
}

func runtimeMaskPaths(files []*os.File, mounts map[string]*os.File, hostMounts map[string]hostMount) (map[string][]string, error) {
	var targets []string
	for _, file := range files {
		target, err := descriptorPath(file)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
		if hostMounts != nil {
			views, err := inheritedFileViews(file, target, hostMounts)
			if err != nil {
				return nil, err
			}
			targets = append(targets, views...)
		}
	}
	return projectMountPaths(targets, mounts)
}

// Attach each projection to the bind that exposes it, including the root
// bind. Applying a mask only after all the binds leaves the lower dentry
// unmasked if the containing host directory is later renamed.
func projectMountPaths(paths []string, mounts map[string]*os.File) (map[string][]string, error) {
	layers := make(map[string][]string)
	if len(paths) == 0 {
		return layers, nil
	}
	slices.Sort(paths)
	layers["/"] = slices.Compact(paths)
	for dest, file := range mounts {
		root, err := descriptorPath(file)
		if err != nil {
			return nil, err
		}
		for _, path := range layers["/"] {
			if relative, ok := relativeWithin(root, path); ok {
				layers[dest] = append(layers[dest], filepath.Join(dest, relative))
			}
		}
		slices.Sort(layers[dest])
	}
	return layers, nil
}

func redundantDirectoryBind(dest string, parents []string, mounts map[string]*os.File) (bool, error) {
	file := mounts[dest]
	info, err := file.Stat()
	if err != nil || !info.IsDir() {
		return false, err
	}
	for i := len(parents) - 1; i >= 0; i-- {
		parent := parents[i]
		relative, ok := relativeWithin(parent, dest)
		if !ok || relative == "." {
			continue
		}
		root, err := descriptorPath(mounts[parent])
		if err != nil {
			return false, err
		}
		path, err := descriptorPath(file)
		return path == filepath.Join(root, relative), err
	}
	return false, nil
}

type hostMount struct {
	device, root, point  string
	parent, fsType       string
	readOnly, propagates bool
}

func readHostMounts() (map[string]hostMount, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return parseHostMounts(string(data))
}

func parseHostMounts(data string) (map[string]hostMount, error) {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	mounts := make(map[string]hostMount)
	for _, line := range strings.Split(strings.TrimSuffix(data, "\n"), "\n") {
		fields := strings.Split(line, " ")
		separator := slices.Index(fields, "-")
		if separator < 6 || len(fields) != separator+4 || fields[0] == "" {
			return nil, errors.New("invalid host mount table")
		}
		root, point := unescape.Replace(fields[3]), unescape.Replace(fields[4])
		if !filepath.IsAbs(point) {
			return nil, errors.New("invalid host mount path")
		}
		mount := hostMount{
			device: fields[2], root: root, point: point, parent: fields[1], fsType: fields[separator+1],
			readOnly: slices.Contains(strings.Split(fields[5], ","), "ro"),
		}
		for _, tag := range fields[6:separator] {
			mount.propagates = mount.propagates || strings.HasPrefix(tag, "shared:") || strings.HasPrefix(tag, "master:")
		}
		if _, duplicate := mounts[fields[0]]; duplicate {
			return nil, errors.New("duplicate host mount ID")
		}
		mounts[fields[0]] = mount
	}
	return mounts, nil
}

// Combine the descriptor's actual mount root with the pathname relative to
// its mount point, then translate that filesystem path into each bind view.
type mountFilePath struct{ device, path string }

func (p mountFilePath) overlaps(other mountFilePath) bool {
	return p.device == other.device && (inside(p.path, other.path) || inside(other.path, p.path))
}

func descriptorMountLocation(file *os.File, mounts map[string]hostMount) (mountFilePath, error) {
	path, err := descriptorPath(file)
	if err != nil {
		return mountFilePath{}, err
	}
	return mountFileLocation(file, path, mounts)
}

// Authorize the underlying filesystem coordinates, including bind mounts
// whose visible paths are inside HOME but whose sources lie elsewhere.
func authorizedWritableBackings(host map[string]hostMount, writable map[string]*os.File, home *os.File, tmp mountFilePath, protected []*os.File, trees []string) (map[string]mountFilePath, bool) {
	homeLocation, err := descriptorMountLocation(home, host)
	if err != nil {
		return nil, false
	}
	protectedLocations := protectedSubmounts(host, trees)
	for _, file := range protected {
		location, err := descriptorMountLocation(file, host)
		if err != nil {
			return nil, false
		}
		protectedLocations = append(protectedLocations, location)
	}
	roots := make(map[string]mountFilePath, len(writable))
	for dest, file := range writable {
		location, err := descriptorMountLocation(file, host)
		if err != nil || location.device != homeLocation.device || location.path == homeLocation.path ||
			!inside(homeLocation.path, location.path) ||
			location.device == tmp.device && inside(location.path, tmp.path) {
			return nil, false
		}
		for _, other := range protectedLocations {
			if location.overlaps(other) {
				return nil, false
			}
		}
		roots[dest] = location
	}
	return roots, true
}

func protectedSubmounts(mounts map[string]hostMount, trees []string) []mountFilePath {
	var locations []mountFilePath
	for _, mount := range mounts {
		for _, tree := range trees {
			if inside(tree, mount.point) {
				locations = append(locations, mountFilePath{mount.device, mount.root})
				break
			}
		}
	}
	return locations
}

func mountFileLocation(file *os.File, path string, mounts map[string]hostMount) (mountFilePath, error) {
	data, err := os.ReadFile("/proc/self/fdinfo/" + strconv.FormatUint(uint64(file.Fd()), 10))
	if err != nil {
		return mountFilePath{}, err
	}
	var mountID string
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			mountID = strings.TrimSpace(value)
			break
		}
	}
	source, ok := mounts[mountID]
	if !ok {
		return mountFilePath{}, errors.New("tracked file mount is missing from the host mount table")
	}
	if !filepath.IsAbs(source.root) {
		return mountFilePath{}, errors.New("tracked file mount has no filesystem root")
	}
	relative, ok := relativeWithin(source.point, path)
	if !ok {
		return mountFilePath{}, errors.New("tracked file is outside its host mount point")
	}
	return mountFilePath{source.device, filepath.Join(source.root, relative)}, nil
}

func (m hostMount) project(location mountFilePath) (string, bool, error) {
	if m.device != location.device {
		return "", false, nil
	}
	if !filepath.IsAbs(m.root) {
		return "", false, errors.New("tracked file mount view has no filesystem root")
	}
	relative, ok := relativeWithin(m.root, location.path)
	return filepath.Join(m.point, relative), ok, nil
}

func inheritedFileViews(file *os.File, path string, mounts map[string]hostMount) ([]string, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	location, err := mountFileLocation(file, path, mounts)
	if err != nil {
		return nil, err
	}
	var views []string
	for _, mount := range mounts {
		view, ok, err := mount.project(location)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		other, err := os.Lstat(view)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if os.SameFile(info, other) {
			views = append(views, view)
		}
	}
	return views, nil
}

type sandboxMountPlan struct {
	pinned     map[string]*os.File
	masks      map[string]bool
	tmpfs      map[string]bool // true for read-only mounts
	configFile string
}

type mountView struct {
	point   string
	backing mountFilePath
}

func (m hostMount) view() mountView {
	return mountView{point: m.point, backing: mountFilePath{m.device, m.root}}
}

func (p sandboxMountPlan) expectedBackings(host map[string]hostMount) (map[mountView]bool, error) {
	if len(host) == 0 {
		return nil, nil // The injected non-Linux test backend has no mount table.
	}
	known := make(map[mountView]bool, len(host)+len(p.pinned))
	for _, mount := range host {
		known[mount.view()] = true
	}
	for dest, file := range p.pinned {
		source, err := descriptorPath(file)
		if err != nil {
			return nil, err
		}
		location, err := mountFileLocation(file, source, host)
		if err != nil {
			return nil, err
		}
		known[mountView{dest, location}] = true
		// FD binds are recursive. Translate only submounts from the
		// parent namespace snapshot used to prepare this launch.
		for _, mount := range host {
			relative, ok := relativeWithin(source, mount.point)
			if ok && relative != "." {
				view := mount.view()
				view.point = filepath.Join(dest, relative)
				known[view] = true
			}
		}
	}
	return known, nil
}

func (p sandboxMountPlan) allows(mount, null hostMount) bool {
	switch {
	case inside("/dev", mount.point), inside("/proc", mount.point):
		return true
	case mount.point == p.configFile:
		return mount.readOnly && mount.fsType == "tmpfs"
	case p.masks[mount.point]:
		return mount.readOnly && mount.device == null.device && mount.root == null.root
	}
	readOnly, planned := p.tmpfs[mount.point]
	return planned && mount.readOnly == readOnly && mount.fsType == "tmpfs" && mount.root == "/"
}

func privateMountCover(effective map[string]hostMount) func(string) (hostMount, bool) {
	children := make(map[string][]string)
	var root string
	for id, mount := range effective {
		if mount.propagates {
			return nil
		}
		if _, hasParent := effective[mount.parent]; hasParent {
			children[mount.parent] = append(children[mount.parent], id)
		} else if mount.point == "/" && root == "" {
			root = id
		} else {
			return nil
		}
	}
	if root == "" {
		return nil
	}
	return func(path string) (hostMount, bool) {
		return coveringSandboxMount(path, root, effective, children)
	}
}

func sandboxMountReportSafe(effective, host map[string]hostMount, expected map[mountView]bool, plan sandboxMountPlan,
	writable map[string]mountFilePath, trees []string, tmp mountFilePath, tmpTrees map[mountFilePath]struct{}, hidden []*os.File) bool {
	cover := privateMountCover(effective)
	if cover == nil {
		return false
	}
	null, ok := cover("/dev/null")
	if !ok || null.point != "/dev/null" {
		return false
	}
	for _, mount := range effective {
		if !expected[mount.view()] && !plan.allows(mount, null) {
			return false
		}
		for path := range writable {
			if mount.point != path && inside(path, mount.point) &&
				(!mount.readOnly || !plan.masks[mount.point] || mount.device != null.device || mount.root != null.root) {
				return false
			}
		}
		if _, approved := writable[mount.point]; !mount.readOnly && !approved && !sandboxRuntimeMount(mount) {
			// Replacing /dev can leave inherited device mounts in mountinfo
			// beneath the new mount, even though the provider cannot reach them.
			top, ok := cover(mount.point)
			if !ok || top == mount {
				return false
			}
		}
	}
	protected := protectedSubmounts(effective, trees)
	if len(writable) != 0 {
		for _, tree := range trees {
			top, ok := cover(tree)
			rel, within := relativeWithin(top.point, tree)
			if !ok || !within || !filepath.IsAbs(top.root) {
				return false
			}
			protected = append(protected, mountFilePath{top.device, filepath.Join(top.root, rel)})
		}
	}
	for dest, location := range writable {
		mount, ok := cover(dest)
		if !ok || mount.point != dest || mount.readOnly || mount.device != location.device || mount.root != location.path {
			return false
		}
		for _, other := range protected {
			if location.overlaps(other) {
				return false
			}
		}
	}
	for _, mount := range effective {
		for tree := range tmpTrees {
			view, location, exposes, err := mount.tmpView(tree)
			if err != nil {
				return false
			}
			if !exposes {
				continue
			}
			top, ok := cover(view)
			if !ok {
				return false
			}
			actual, sameTree, _, err := top.tmpView(tree)
			if err != nil {
				return false
			}
			if actual != view || sameTree != location {
				continue
			}
			file := plan.pinned[view]
			if file == nil || top.point != view || location == tmp {
				return false
			}
			approved, err := descriptorMountLocation(file, host)
			if err != nil || approved != location {
				return false
			}
		}
	}
	for _, file := range hidden {
		location, err := descriptorMountLocation(file, host)
		if err != nil {
			return false
		}
		for _, mount := range effective {
			view, exposes, err := mount.project(location)
			if err != nil {
				return false
			}
			if exposes {
				top, ok := cover(view)
				actual, sameDevice, err := top.project(location)
				if !ok || err != nil || sameDevice && actual == view {
					return false
				}
			}
		}
	}
	return true
}

// Follow mount parents as the VFS does. A nearer sibling or a stacked mount
// can hide a deeper mount, even though both appear in mountinfo.
func coveringSandboxMount(path, root string, mounts map[string]hostMount, children map[string][]string) (hostMount, bool) {
	id := root
	for range len(mounts) {
		next := ""
		for _, child := range children[id] {
			point := mounts[child].point
			if !inside(point, path) {
				continue
			}
			if next == "" || len(point) < len(mounts[next].point) {
				next = child
			} else if point == mounts[next].point {
				return hostMount{}, false
			}
		}
		if next == "" {
			return mounts[id], true
		}
		id = next
	}
	return hostMount{}, false
}

func sandboxRuntimeMount(mount hostMount) bool {
	switch mount.point {
	case "/tmp", "/dev", "/dev/shm":
		return mount.fsType == "tmpfs"
	case "/proc":
		return mount.fsType == "proc"
	case "/dev/pts":
		return mount.fsType == "devpts"
	case "/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom", "/dev/tty":
		return mount.fsType == "devtmpfs" || mount.fsType == "tmpfs"
	default:
		return false
	}
}

// A mount can expose all of /tmp through an ancestor, or a file or directory
// beneath it through a bind of that descendant.
func (m hostMount) tmpView(tmp mountFilePath) (string, mountFilePath, bool, error) {
	view, ok, err := m.project(tmp)
	if err != nil || ok {
		return view, tmp, ok, err
	}
	if m.device == tmp.device && inside(tmp.path, m.root) {
		return m.point, mountFilePath{m.device, m.root}, true, nil
	}
	return "", mountFilePath{}, false, nil
}

// Include filesystems attached beneath /tmp. A bind from a larger filesystem
// mounted elsewhere retains that filesystem's backing location.
func hostTmpBackings(tmp mountFilePath, mounts map[string]hostMount) map[mountFilePath]struct{} {
	if len(mounts) == 0 {
		return nil
	}
	backings := map[mountFilePath]struct{}{tmp: {}}
	for _, mount := range mounts {
		if mount.device == tmp.device || !inside("/tmp", mount.point) || !filepath.IsAbs(mount.root) {
			continue
		}
		boundFromOutside := false
		for _, outside := range mounts {
			if outside.device == mount.device && outside.root != mount.root && inside(outside.root, mount.root) && !inside("/tmp", outside.point) {
				boundFromOutside = true
				break
			}
		}
		if !boundFromOutside {
			backings[mountFilePath{mount.device, mount.root}] = struct{}{}
		}
	}
	return backings
}

func hostTmpMountAliases(trees map[mountFilePath]struct{}, mounts map[string]hostMount) (dirs, files []string, err error) {
	views := make(map[string]mountFilePath)
	for tree := range trees {
		for _, mount := range mounts {
			view, location, ok, err := mount.tmpView(tree)
			if err != nil {
				return nil, nil, err
			}
			if ok && view != "/tmp" {
				if prior, found := views[view]; found && prior != location {
					return nil, nil, errors.New("ambiguous host temporary mount view")
				}
				views[view] = location
			}
		}
	}
	for view, location := range views {
		file, err := openSandboxMountSource(view, false)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		actual, locationErr := mountFileLocation(file, view, mounts)
		info, statErr := file.Stat()
		_ = file.Close()
		if locationErr != nil || statErr != nil {
			return nil, nil, errors.Join(locationErr, statErr)
		}
		if actual != location {
			continue
		}
		switch {
		case view == "/":
			return nil, nil, errors.New("host temporary directory is mounted at root")
		case info.IsDir():
			dirs = append(dirs, view)
		case info.Mode().IsRegular():
			files = append(files, view)
		default:
			return nil, nil, errors.New("unsupported host temporary mount type")
		}
	}
	return dirs, files, nil
}

// Bubblewrap cannot remount a subtree read-only when lookup reaches an
// unsearchable directory. Cover that directory so a later permission change
// cannot expose the inherited writable mounts.
func inaccessibleWritableMountParents(mounts map[string]hostMount) ([]string, error) {
	var paths []string
	for _, mount := range mounts {
		if mount.readOnly {
			continue
		}
		for path := mount.point; ; path = filepath.Dir(path) {
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrPermission) && path != "/" {
				continue
			}
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
				break
			}
			if err != nil {
				return nil, err
			}
			if path != mount.point {
				if !info.IsDir() {
					return nil, errors.New("invalid inaccessible mount parent")
				}
				paths = append(paths, path)
			}
			break
		}
	}
	return paths, nil
}

func projectTmpAliases(views []string, mounts map[string]*os.File) (map[string][]string, error) {
	layers, err := projectMountPaths(views, mounts)
	for layer, paths := range layers {
		layers[layer] = slices.DeleteFunc(paths, func(path string) bool {
			return path == layer || layer == "/" && inside("/tmp", path)
		})
	}
	return layers, err
}

func relativeWithin(root, path string) (string, bool) {
	relative, err := filepath.Rel(root, path)
	return relative, err == nil && relative != ".." && !strings.HasPrefix(relative, "../")
}

func requireRegularRuntimeFile(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid pinned runtime environment file")
	}
	return nil
}

func descriptorPath(file *os.File) (string, error) {
	if runtime.GOOS != "linux" {
		return file.Name(), nil
	}
	path, err := os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(file.Fd()), 10))
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("pinned file has no usable path")
	}
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	nameInfo, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, nameInfo) {
		return "", errors.New("pinned file has no matching live path")
	}
	return path, nil
}

func sandboxMountSource(path string, directory bool) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if directory && info.IsDir() || !directory && info.Mode().IsRegular() {
		return filepath.Abs(resolved)
	}
	return "", errors.New("invalid sandbox mount source")
}

// Resolve each component before applying ".." to reject paths that traverse
// a directory controlled by the worktree.
func resolveSandboxDirectory(path, worktree string) (string, error) {
	return resolveOutsideWorktree(path, worktree, true)
}

func resolveOutsideWorktree(path, worktree string, directoryOnly bool) (string, error) {
	refused := errors.New("invalid sandbox directory path")
	if !filepath.IsAbs(path) {
		return "", refused
	}
	tree, err := os.Stat(worktree)
	if err != nil {
		return "", err
	}
	dir := "/"
	for links := 0; path != ""; {
		var component string
		component, path, _ = strings.Cut(path, "/")
		switch component {
		case "", ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		next := filepath.Join(dir, component)
		if inside(worktree, next) {
			return "", refused
		}
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			links++
			if links > 40 {
				return "", unix.ELOOP
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(target) {
				dir = "/"
			}
			path = target + "/" + path
			continue
		}
		if (!info.IsDir() && (directoryOnly || path != "")) || os.SameFile(info, tree) {
			return "", refused
		}
		dir = next
	}
	return dir, nil
}

func linkedGitDirs(worktree string) ([]string, error) {
	git := filepath.Join(worktree, ".git")
	info, err := os.Stat(git)
	if errors.Is(err, os.ErrNotExist) || err == nil && info.IsDir() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("invalid gitfile")
	}
	data, err := ReadArtifact(git)
	if err != nil {
		return nil, err
	}
	target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok || target == "" {
		return nil, errors.New("invalid gitfile")
	}
	gitDir := pathutil.Join(worktree, target)
	data, err = ReadArtifact(filepath.Join(gitDir, "commondir"))
	if errors.Is(err, os.ErrNotExist) {
		return []string{gitDir}, nil
	}
	if err != nil {
		return nil, err
	}
	common := strings.TrimRight(string(data), "\r\n")
	if common == "" {
		return nil, errors.New("empty git common directory")
	}
	return []string{gitDir, pathutil.Join(gitDir, common)}, nil
}
