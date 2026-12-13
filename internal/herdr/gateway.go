// Package herdr owns the finite Engineer's terminal transport boundary.
package herdr

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyshlex"
	"github.com/uuta/sushisoup/internal/pytemp"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func object(value any) *pyjson.Object {
	v, _ := value.(*pyjson.Object)
	if v == nil {
		return pyjson.O()
	}
	return v
}
func falsyObject(value any) (*pyjson.Object, error) {
	if !pyjson.Truthy(value) {
		return pyjson.O(), nil
	}
	if v, ok := strict(value); ok {
		return v, nil
	}
	return nil, reviewprotocol.NewError(reviewprotocol.ClassAttributeError, "value has no attribute 'get'")
}
func strict(value any) (*pyjson.Object, bool) {
	v, ok := value.(*pyjson.Object)
	return v, ok && v != nil
}
func member(value any, choices ...string) bool {
	for _, choice := range choices {
		if pyjson.Equal(value, choice) {
			return true
		}
	}
	return false
}
func merge(a, b *pyjson.Object) *pyjson.Object {
	out := a.Copy()
	for _, f := range b.Fields {
		out.Set(f.Key, f.Value)
	}
	return out
}

var sessionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
var agentPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
var identityKeys = []string{"session", "workspace_id", "pane_id", "agent_name", "terminal_id"}

func protocolIdentity(values *pyjson.Object) (*pyjson.Object, error) {
	for _, key := range identityKeys {
		v, ok := values.Get(key).(string)
		if !ok || v == "" || strings.HasPrefix(v, "-") {
			return nil, Failure(ClassMalformedJSON, "Herdr returned an invalid identity", nil)
		}
	}
	if !agentPattern.MatchString(values.Get("agent_name").(string)) {
		return nil, Failure(ClassMalformedJSON, "invalid Herdr agent name", nil)
	}
	if session := values.Get("session").(string); !sessionPattern.MatchString(session) || session == "default" {
		return nil, Failure(ClassLegacyIdentity, "a dedicated named Herdr session is required", nil)
	}
	return values, nil
}

// Transport returns decoded-text streams and the process return code. It inherits
// the service environment, creates no session, and never cancels on service stop.
type Transport func([]string, time.Duration) (string, string, int, error)

func CLI(args []string, timeout time.Duration) (string, string, int, error) {
	return cli(args, timeout, nil)
}

func cli(args []string, timeout time.Duration, environment []string) (string, string, int, error) {
	return cliWithContext(context.Background(), args, timeout, environment)
}

func cliWithContext(parent context.Context, args []string, timeout time.Duration, environment []string) (string, string, int, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := runtimeenv.Command(ctx, environment, "herdr", args...)
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", "", 0, Failure(ClassHerdrTimeout, "Herdr terminal operation timed out", nil)
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return "", "", 0, Failure(ClassServerAbsent, "Herdr CLI/server unavailable; start the dedicated Herdr server", nil)
	}
	if !utf8.Valid(stdout.Bytes()) || !utf8.Valid(stderr.Bytes()) {
		return "", "", 0, reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "Herdr output is not valid UTF-8")
	}
	code := 0
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) && !errors.Is(err, exec.ErrWaitDelay) {
		return "", "", code, err
	}
	universal := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n") }
	return universal(stdout.String()), universal(stderr.String()), code, nil
}

type Gateway struct {
	Session, Engine, Cwd string
	Binary               func() (string, error)
	Lookup               func(string) (string, bool)
	Transport            Transport
	// Launchctl reads the dedicated job; nil skips the macOS ownership gate.
	Launchctl                         func() (string, error)
	UUID                              func() (string, error)
	Temp                              pytemp.Cache
	EnvAckTimeout, EnvAckPollInterval time.Duration
}

func New(session, engine string, lookup func(string) (string, bool), transport Transport, uuid func() (string, error), cwd string) (*Gateway, error) {
	if engine == "" {
		engine = "codex"
	}
	if engine != "codex" && engine != "claude" && engine != "opencode" && engine != "agy" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "unsupported Engineer engine")
	}
	session, err := dedicatedSession(session, lookup)
	if err != nil {
		return nil, err
	}
	if transport == nil {
		transport = CLI
	}
	g := &Gateway{Session: session, Engine: engine, Lookup: lookup, Transport: transport, UUID: uuid, Cwd: cwd}
	if runtime.GOOS == "darwin" {
		g.Launchctl = func() (string, error) { return herdrLaunchdJob(context.Background(), nil) }
	}
	return g, nil
}
func NewWithEnvironment(session, engine string, env runtimeenv.Environment, uuid func() (string, error), cwd string) (*Gateway, error) {
	child := env.Child()
	g, err := New(session, engine, env.ChildLookup, func(args []string, timeout time.Duration) (string, string, int, error) {
		return cliWithContext(env.CommandContext(), args, timeout, child)
	}, uuid, cwd)
	if err != nil {
		return nil, err
	}
	g.Binary = env.Binary
	if g.Launchctl != nil {
		g.Launchctl = func() (string, error) { return herdrLaunchdJob(env.CommandContext(), child) }
	}
	return g, nil
}

func (g *Gateway) Call(args []string, timeout time.Duration) (*pyjson.Object, error) {
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	out, errout, code, err := g.Transport(append([]string{"--session", g.Session}, args...), timeout)
	if err != nil {
		return nil, err
	}
	if len(args) >= 2 && args[0] == "pane" && args[1] == "run" && code == 0 && out == "" && errout == "" {
		return pyjson.O(), nil
	}
	raw := out
	if code != 0 {
		raw = errout
	}
	value, err := pyjson.DecodeWithOptions([]byte(raw), pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
	if err != nil {
		return nil, Failure(ClassMalformedJSON, "Herdr returned malformed JSON", nil)
	}
	doc, ok := strict(value)
	if !ok {
		return nil, Failure(ClassMalformedJSON, "Herdr returned a non-object response", nil)
	}
	if pyjson.Truthy(doc.Get("error")) {
		rawCode := object(doc.Get("error")).Get("code")
		evidence := pyjson.O("response", doc)
		code, _ := rawCode.(string)
		switch Code(code) {
		case CodeServerNotRunning:
			return nil, Failure(ClassServerAbsent, "Dedicated Herdr server absent; start its launchd job", evidence)
		case CodeTimeout:
			return nil, Failure(ClassHerdrTimeout, "Herdr operation timed out", evidence)
		case CodeAgentNotFound, CodeAgentNameNotFound, CodeAgentNotRunning, CodeAgentPaneNotFound, CodePaneNotFound, CodeWorkspaceNotFound:
			return nil, Failure(ClassMissingAgent, "Original Engineer is missing; inspect without restarting/adopting", evidence)
		case CodeAgentBlocked:
			message := "Engineer is blocked; inspect the dialog; no input sent"
			if g.Engine == "claude" || g.Engine == "agy" {
				message = "Engineer is blocked; no input sent." + g.BlockedAdvice(nil)
			}
			return nil, Failure(ClassAgentBlocked, message, evidence)
		}
		if !pyjson.Truthy(rawCode) {
			rawCode = string(CodeUnknown)
		}
		return nil, rejected(ClassHerdrRejected, pyjson.Str(rawCode), evidence)
	}
	if code != 0 {
		return nil, Failure(ClassMalformedJSON, "Herdr failed without a typed error", nil)
	}
	body, exists := doc.Lookup("result")
	if !exists {
		body = doc
	}
	if result, ok := strict(body); ok {
		return result, nil
	}
	return nil, Failure(ClassMalformedJSON, "Herdr result must be an object", nil)
}
func (g *Gateway) snapshot() (*pyjson.Object, error) {
	body, err := g.Call([]string{"api", "snapshot"}, 0)
	if err != nil {
		return nil, err
	}
	snapshot, ok := strict(body.Get("snapshot"))
	if ok {
		for _, key := range []string{"workspaces", "panes", "agents"} {
			items, valid := snapshot.Get(key).([]any)
			if !valid {
				ok = false
				break
			}
			for _, item := range items {
				if _, valid = strict(item); !valid {
					ok = false
				}
			}
		}
	}
	if !ok {
		return nil, Failure(ClassMalformedJSON, "invalid Herdr session snapshot", nil)
	}
	return snapshot, nil
}

type Opened struct {
	Identity SessionIdentity
	Created  bool
}

func (g *Gateway) Open(path, root string) (Opened, error) {
	empty := Opened{}
	if err := g.checkServerOwnership(); err != nil {
		return empty, err
	}
	if !filepath.IsAbs(path) || !filepath.IsAbs(root) {
		return empty, reviewprotocol.NewError(reviewprotocol.ClassValueError, "Herdr worktree and repository root paths must be absolute")
	}
	before, err := g.snapshot()
	if err != nil {
		return empty, err
	}
	args := []string{"worktree", "open", "--cwd", root, "--path", path, "--no-focus"}
	ambiguous := false
	result, err := g.Call(args, 0)
	var failure *Error
	if errors.As(err, &failure) && failure.IsClass(ClassHerdrTimeout, ClassMalformedJSON, ClassServerAbsent) {
		ambiguous = true
		live, e := g.snapshot()
		if e != nil {
			var typed *Error
			if errors.As(e, &typed) && typed.NotAttempted() {
				return empty, Failure(ClassCreationAmbiguous, "Cannot reconcile worktree creation; no resources closed", nil)
			}
			return empty, e
		}
		count := 0
		for _, v := range live.Get("workspaces").([]any) {
			worktree, e := falsyObject(object(v).Get("worktree"))
			if e != nil {
				return empty, e
			}
			if worktree.Get("checkout_path") == path {
				count++
			}
		}
		if count != 1 {
			return empty, Failure(ClassCreationAmbiguous, "Cannot reconcile worktree creation; no resources closed", nil)
		}
		result, err = g.Call(args, 0)
		if errors.As(err, &failure) && failure.NotAttempted() {
			return empty, Failure(ClassCreationAmbiguous, "Cannot reconcile worktree creation; no resources closed", nil)
		}
	}
	if err != nil {
		return empty, err
	}
	workspace, wok := strict(result.Get("workspace"))
	pane, pok := strict(result.Get("root_pane"))
	already, aok := result.Get("already_open").(bool)
	if !wok {
		return empty, Failure(ClassCreationAmbiguous, "Herdr open response has no verifiable root identity", nil)
	}
	workspaceID, exists := workspace.Lookup("workspace_id")
	if !exists {
		return empty, Failure(ClassCreationAmbiguous, "Herdr open response has no verifiable root identity", nil)
	}
	if id, ok := workspaceID.(string); !ok || id == "" || strings.HasPrefix(id, "-") {
		return empty, Failure(ClassMalformedJSON, "Herdr returned an invalid identity", nil)
	}
	worktree, err := falsyObject(workspace.Get("worktree"))
	if err != nil {
		return empty, err
	}
	if worktree.Get("checkout_path") != path || !pok || pane.Get("workspace_id") != workspaceID || !aok {
		return empty, Failure(ClassCreationAmbiguous, "Herdr open response has no verifiable root identity", nil)
	}
	paneID, exists := pane.Lookup("pane_id")
	if !exists {
		return empty, Failure(ClassCreationAmbiguous, "Herdr open response has no verifiable root identity", nil)
	}
	if id, ok := paneID.(string); !ok || id == "" || strings.HasPrefix(id, "-") {
		return empty, Failure(ClassMalformedJSON, "Herdr returned an invalid identity", nil)
	}
	uuid, err := g.UUID()
	if err != nil {
		return empty, err
	}
	name := "eng-" + strings.ReplaceAll(uuid, "-", "")[:28]
	if _, exists := pane.Lookup("terminal_id"); !exists {
		return empty, Failure(ClassCreationAmbiguous, "Herdr open response has no verifiable root identity", nil)
	}
	identity, err := protocolIdentity(pyjson.O("session", g.Session, "workspace_id", workspace.Get("workspace_id"), "pane_id", pane.Get("pane_id"), "agent_name", name, "terminal_id", pane.Get("terminal_id")))
	if err != nil {
		return empty, err
	}
	created := !ambiguous && !already
	for _, w := range before.Get("workspaces").([]any) {
		if object(w).Get("workspace_id") == identity.Get("workspace_id") {
			created = false
		}
	}
	return Opened{sessionIdentity(identity), created}, nil
}
func (g *Gateway) Rollback(opened Opened) error {
	if !opened.Created {
		return nil
	}
	id := opened.Identity.protocolObject()
	snapshot, err := g.snapshot()
	if err != nil {
		return err
	}
	panes := []*pyjson.Object{}
	for _, p := range snapshot.Get("panes").([]any) {
		if object(p).Get("workspace_id") == id.Get("workspace_id") {
			panes = append(panes, object(p))
		}
	}
	changed := len(panes) != 1
	if !changed {
		changed = panes[0].Get("pane_id") != id.Get("pane_id") || panes[0].Get("terminal_id") != id.Get("terminal_id") || pyjson.Truthy(panes[0].Get("agent"))
	}
	for _, a := range snapshot.Get("agents").([]any) {
		if object(a).Get("workspace_id") == id.Get("workspace_id") {
			changed = true
		}
	}
	if changed {
		return Failure(ClassCreationAmbiguous, "Owned workspace changed; refusing rollback", nil)
	}
	_, err = g.Call([]string{"workspace", "close", pyjson.Str(id.Get("workspace_id"))}, 0)
	return err
}
func (g *Gateway) target(id *pyjson.Object) error {
	if id.Get("session") != g.Session {
		return Failure(ClassReplacedAgent, "gateway session differs from persisted identity", nil)
	}
	return nil
}
func (g *Gateway) Verify(id *pyjson.Object) (*pyjson.Object, error) {
	if err := g.target(id); err != nil {
		return nil, err
	}
	result, err := g.Call([]string{"agent", "get", pyjson.Str(id.Get("agent_name"))}, 0)
	if err != nil {
		return nil, err
	}
	agent, ok := strict(result.Get("agent"))
	if !ok {
		return nil, Failure(ClassMalformedJSON, "agent get has no agent object", nil)
	}
	expected := pyjson.O("name", id.Get("agent_name"), "workspace_id", id.Get("workspace_id"), "pane_id", id.Get("pane_id"), "terminal_id", id.Get("terminal_id"), "agent", g.Engine)
	for _, f := range expected.Fields {
		if !pyjson.Equal(agent.Get(f.Key), f.Value) {
			return nil, Failure(ClassReplacedAgent, "Original Engineer identity changed (including restored agents); no prompt sent", pyjson.O("identity", id, "observed_agent", agent))
		}
	}
	return agent, nil
}
func (g *Gateway) PrepareEnvironment(id *pyjson.Object, runner, machine, opencodeConfig string) error {
	if err := g.checkServerOwnership(); err != nil {
		return err
	}
	if err := g.target(id); err != nil {
		return err
	}
	snapshot, err := g.snapshot()
	if err != nil {
		return err
	}
	panes := []*pyjson.Object{}
	for _, p := range snapshot.Get("panes").([]any) {
		if object(p).Get("pane_id") == id.Get("pane_id") {
			panes = append(panes, object(p))
		}
	}
	if len(panes) != 1 || panes[0].Get("terminal_id") != id.Get("terminal_id") || panes[0].Get("workspace_id") != id.Get("workspace_id") || pyjson.Truthy(panes[0].Get("agent")) {
		return Failure(ClassReplacedAgent, "Engineer startup shell is missing or occupied; refusing environment input", nil)
	}
	lookup := func(key string) string { v, _ := g.Lookup(key); return v }
	directory, err := g.Temp.New(lookup, g.Cwd, "sushisoup-engineer-env-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	script := filepath.Join(directory, "prepare.sh")
	ack := filepath.Join(directory, "ready")
	var binary string
	if g.Binary != nil {
		binary, err = g.Binary()
	} else {
		home, present := g.Lookup("HOME")
		home, err = runtimeenv.PythonHome(home, present, runtimeenv.AccountHome)
		binary = pathutil.Join(home, ".local/share/sushisoup/bin/sushisoup")
	}
	if err != nil {
		return err
	}
	setup := []string{"unset " + runtimeenv.FileKey}
	if path, set := g.Lookup(runtimeenv.FileKey); set {
		setup[0] = "export " + runtimeenv.FileKey + "=" + pyshlex.Quote(path)
	}
	if g.Engine == "opencode" {
		setup = append(setup, "export OPENCODE_CONFIG="+pyshlex.Quote(opencodeConfig))
	}
	setup = append(setup, pyshlex.Join([]string{binary, "check-identity", "--runner", runner, "--machine", machine}), ": > "+pyshlex.Quote(ack))
	text := strings.Join(setup, " && ") + "\n"
	if err = os.WriteFile(script, []byte(text), 0600); err != nil {
		return err
	}
	if _, err = g.Call([]string{"pane", "run", pyjson.Str(id.Get("pane_id")), ". " + pyshlex.Quote(script)}, 0); err != nil {
		return err
	}
	timeout, poll := g.EnvAckTimeout, g.EnvAckPollInterval
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	if poll == 0 {
		poll = 100 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if info, e := os.Stat(ack); e == nil && info.Mode().IsRegular() {
			return nil
		}
		time.Sleep(poll)
	}
	return Failure(ClassDeliveryNotAttempted, "Engineer environment not acknowledged: check ~/.config/sushisoup/env or SUSHISOUP_ENV_FILE and run sushisoup check-identity with the service runner/machine IDs", nil)
}
func (g *Gateway) Start(id *pyjson.Object, argv []string) error {
	if err := g.checkServerOwnership(); err != nil {
		return err
	}
	if err := g.target(id); err != nil {
		return err
	}
	args := append([]string{"agent", "start", pyjson.Str(id.Get("agent_name")), "--kind", g.Engine, "--pane", pyjson.Str(id.Get("pane_id")), "--timeout", "120000", "--"}, argv...)
	_, err := g.Call(args, 125*time.Second)
	var failure *Error
	if errors.As(err, &failure) && failure.IsClass(ClassHerdrRejected) {
		switch Code(failure.Code) {
		case CodeAgentPaneBusy:
			return rejected(ClassStartNotAttempted, failure.Code, failure.Evidence)
		case CodeAgentNotReady:
			if _, e := g.Precheck(id); e != nil {
				return e
			}
			return Failure(ClassDeliveryNotAttempted, "Engineer startup is not ready", nil)
		}
	}
	if err != nil {
		return err
	}
	_, err = g.Verify(id)
	return err
}
func (g *Gateway) BlockedAdvice(rule any) string {
	if g.Engine == "agy" {
		return " `agy` を起動してログインを済ませ、`herdr integration install antigravity-cli` が入っているか確認する。ダイアログを見て判断し、機械的に答えない"
	}
	if g.Engine == "opencode" {
		return " `opencode auth login` でログインを済ませ、`herdr integration install opencode` が入っているか確認する。ダイアログを見て判断し、機械的に答えない"
	}
	if g.Engine == "claude" {
		return " For directory trust, have the owner trust this worktree in Claude Code (projects[<absolute worktree path>].hasTrustDialogAccepted in ~/.claude.json). For permission blocking, inspect ~/.claude/settings.json and managed policy: bypassPermissions must be allowed and skipDangerousModePermissionPrompt true. Complete login/onboarding manually with the normal ~/.claude and retain its Herdr hook. Inspect the dialog; do not blindly answer it."
	}
	if pyjson.Equal(rule, "trust_directory") {
		return " Trust the worktrees root in ~/.codex/config.toml before retrying."
	}
	return " Inspect the dialog; do not blindly answer it."
}
func (g *Gateway) Precheck(id *pyjson.Object) (*pyjson.Object, error) {
	agent, err := g.Verify(id)
	if err != nil {
		return nil, err
	}
	result, err := g.Call([]string{"agent", "explain", pyjson.Str(id.Get("agent_name")), "--json"}, 0)
	if err != nil {
		return nil, err
	}
	value, exists := result.Lookup("explain")
	if !exists {
		value = result
	}
	explain, ok := strict(value)
	if !ok {
		return nil, Failure(ClassMalformedJSON, "invalid agent explain snapshot", nil)
	}
	evidence := pyjson.O("identity", id, "precheck", explain)
	state := agent.Get("agent_status")
	if pyjson.Equal(state, "blocked") || pyjson.Equal(explain.Get("state"), "blocked") {
		rule := object(explain.Get("matched_rule"))
		return nil, Failure(ClassAgentBlocked, "Engineer blocked before delivery."+g.BlockedAdvice(rule.Get("id")), evidence)
	}
	if pyjson.Equal(state, "unknown") || pyjson.Equal(explain.Get("state"), "unknown") {
		return nil, Failure(ClassAgentUnknown, "Herdr cannot classify the Engineer", evidence)
	}
	if !member(state, "idle", "done") || !member(explain.Get("state"), "idle", "done") || !g.hasIdleEvidence(explain) {
		return nil, Failure(ClassDeliveryNotAttempted, "Engineer lacks matched idle manifest evidence; no prompt sent", evidence)
	}
	return explain, nil
}

func (g *Gateway) hasIdleEvidence(explain *pyjson.Object) bool {
	if pyjson.Equal(explain.Get("fallback_reason"), "default_known_agent_idle_fallback") {
		return g.Engine == "agy" && agyIdleFooterEvidence(explain)
	}
	rule := object(explain.Get("matched_rule"))
	matched, explicit := rule.Lookup("matched")
	return pyjson.Truthy(rule.Get("id")) && member(rule.Get("state"), "idle", "done") &&
		(!explicit || pyjson.Truthy(matched)) && pyjson.Truthy(explain.Get("manifest_version")) &&
		!pyjson.Truthy(explain.Get("skip_state_update")) && !pyjson.Truthy(explain.Get("screen_detection_skipped"))
}

var agyIdleFooter = regexp.MustCompile(`(?m)^\s*─{3,}\s*\? for shortcuts\b`)

// Herdr's agy manifest can report an idle fallback even on an empty pane.
// Require a live prompt footer from a complete, unskipped screen evaluation.
func agyIdleFooterEvidence(explain *pyjson.Object) bool {
	matchedRule, present := explain.Lookup("matched_rule")
	version, _ := explain.Get("manifest_version").(string)
	rules, _ := explain.Get("evaluated_rules").([]any)
	if !present || matchedRule != nil || strings.TrimSpace(version) == "" || len(rules) == 0 ||
		explain.Get("skip_state_update") != false || explain.Get("screen_detection_skipped") != false {
		return false
	}
	foundFooter := false
	for _, value := range rules {
		rule := object(value)
		if rule.Get("matched") != false {
			return false
		}
		if rule.Get("region") == "bottom_non_empty_lines(2)" {
			preview, _ := object(rule.Get("evidence")).Get("region_preview").(string)
			foundFooter = foundFooter || agyIdleFooter.MatchString(preview)
		}
	}
	return foundFooter
}

// agentSessionID accepts only the ID variant of Herdr's AgentSessionInfo.
// Paths and malformed optional session reports do not affect prompt delivery.
func agentSessionID(value any) string {
	session, ok := strict(value)
	if !ok || session.Get("kind") != "id" {
		return ""
	}
	for _, key := range []string{"source", "agent", "value"} {
		v, ok := session.Get(key).(string)
		if !ok || v == "" {
			return ""
		}
	}
	return session.Get("value").(string)
}

// ObserveSession reads the persisted Engineer once without requiring an idle state.
func (g *Gateway) ObserveSession(id *pyjson.Object) (string, error) {
	agent, err := g.Verify(id)
	if err != nil {
		return "", err
	}
	return agentSessionID(agent.Get("agent_session")), nil
}

func (g *Gateway) deliver(id *pyjson.Object, text string) (*pyjson.Object, error) {
	if err := g.checkServerOwnership(); err != nil {
		return nil, err
	}
	explain, err := g.Precheck(id)
	if err != nil {
		return nil, err
	}
	evidence := pyjson.O("identity", id, "precheck", explain)
	current, err := g.Verify(id)
	if err == nil && !member(current.Get("agent_status"), "idle", "done") {
		err = Failure(ClassDeliveryNotAttempted, "Engineer changed state before submit; nothing sent", nil)
	}
	var failure *Error
	if err != nil {
		if errors.As(err, &failure) && failure.NotAttempted() {
			failure.Evidence = merge(evidence, failure.Evidence)
		}
		return nil, err
	}
	result, err := g.Call([]string{"agent", "prompt", pyjson.Str(id.Get("agent_name")), text, "--wait", "--until", "working", "--until", "blocked", "--timeout", "15000"}, 20*time.Second)
	if err != nil {
		if !errors.As(err, &failure) || !failure.NotAttempted() {
			return nil, err
		}
		if failure.IsClass(ClassAgentBlocked) {
			failure.Evidence = merge(evidence, pyjson.O("submit", failure.Evidence))
			return nil, failure
		}
		evidence.Set("submit", merge(pyjson.O("error", failure.Code), failure.Evidence))
		switch reviewprotocol.Class(failure.Class) {
		case ClassMissingAgent:
			if object(object(failure.Evidence.Get("response")).Get("error")).Get("code") == string(CodeAgentNotRunning) {
				break
			}
			fallthrough
		case ClassServerAbsent:
			failure.Evidence = evidence
			return nil, failure
		}
		return nil, Failure(ClassDeliveryUncertain, "Herdr submit outcome uncertain; automatic resend forbidden", evidence)
	}
	evidence.Set("submit", result)
	rawAgent, exists := result.Lookup("agent")
	if !exists {
		return nil, Failure(ClassDeliveryUncertain, "Cannot verify submitted Engineer identity", evidence)
	}
	agent, ok := strict(rawAgent)
	if !ok {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassAttributeError, "agent has no attribute 'get'")
	}
	for _, pair := range [][2]string{{"name", "agent_name"}, {"pane_id", "pane_id"}, {"workspace_id", "workspace_id"}, {"terminal_id", "terminal_id"}} {
		if !pyjson.Equal(agent.Get(pair[0]), id.Get(pair[1])) {
			return nil, Failure(ClassDeliveryUncertain, "Cannot verify submitted Engineer identity", evidence)
		}
	}
	state, present := agent.Lookup("agent_status")
	if !present {
		return nil, Failure(ClassDeliveryUncertain, "Cannot verify submitted Engineer identity", evidence)
	}
	if !member(state, "working", "blocked") {
		return nil, Failure(ClassDeliveryUncertain, "Submit did not prove working/blocked; never resend automatically", evidence)
	}
	var blocker any
	if pyjson.Equal(state, "blocked") {
		blocker = "Engineer blocked after submission; inspect dialog"
		if g.Engine == "claude" || g.Engine == "agy" {
			blocker = blocker.(string) + g.BlockedAdvice(nil)
		}
	}
	evidence.Set("inspection_blocker", blocker)
	if sessionID := agentSessionID(current.Get("agent_session")); sessionID != "" {
		evidence.Set("session_id", sessionID)
	}
	return evidence, nil
}

// closeWorkspace matches the persisted identity, allowing new terminals for agentless restores.
// workspace close preserves the Git worktree and branch.
func (g *Gateway) closeWorkspace(id *pyjson.Object, path string, snapshot *pyjson.Object) (string, string, error) {
	if err := g.target(id); err != nil {
		return "", "", err
	}
	var workspace *pyjson.Object
	count := 0
	for _, v := range snapshot.Get("workspaces").([]any) {
		w := object(v)
		if pyjson.Equal(w.Get("workspace_id"), id.Get("workspace_id")) {
			workspace = w
			count++
		}
	}
	if count == 0 {
		return "absent", "workspace absent from session snapshot", nil
	}
	mismatch := func() (string, string, error) { return "mismatch", "workspace identity differs from recorded run", nil }
	if count != 1 || path == "" || object(workspace.Get("worktree")).Get("checkout_path") != path {
		return mismatch()
	}
	agents := 0
	for _, v := range snapshot.Get("agents").([]any) {
		a := object(v)
		if !pyjson.Equal(a.Get("workspace_id"), id.Get("workspace_id")) {
			continue
		}
		agents++
		expected := pyjson.O("name", id.Get("agent_name"), "pane_id", id.Get("pane_id"), "terminal_id", id.Get("terminal_id"), "agent", g.Engine)
		for _, f := range expected.Fields {
			if !pyjson.Equal(a.Get(f.Key), f.Value) {
				return mismatch()
			}
		}
	}
	if agents > 1 {
		return mismatch()
	}
	found := false
	for _, v := range snapshot.Get("panes").([]any) {
		p := object(v)
		if pyjson.Equal(p.Get("workspace_id"), id.Get("workspace_id")) && pyjson.Equal(p.Get("pane_id"), id.Get("pane_id")) {
			if found || (agents > 0 && !pyjson.Equal(p.Get("terminal_id"), id.Get("terminal_id"))) {
				return mismatch()
			}
			found = true
		}
	}
	if !found {
		return mismatch()
	}
	if _, err := g.Call([]string{"workspace", "close", pyjson.Str(id.Get("workspace_id"))}, 0); err != nil {
		return "", "", err
	}
	return "closed", "finished run workspace closed", nil
}
