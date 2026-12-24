package reviewprocess

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

const agyReviewSettings = `{"agentMode":"","enableTerminalSandbox":false,"toolPermission":"request-review","artifactReviewPolicy":"always-proceed","notifications":false,"showFeedbackSurvey":false,"historySize":0,"permissions":{"allow":["read_file(*)","command(git show)","command(git diff)","command(git log)","command(git status)"],"deny":["write_file(*)","read_url(*)","execute_url(*)","download_url(*)","mcp(*)"]}}`

const agyToolLimit = "Shell commands allow only direct git show, git diff, git log and git status (do not use wrappers such as rtk, compound commands with other programs, or shell redirections). Use file-reading and search tools for files; all writes, network/URL tools, and MCP tools are denied."

func agyCLIArgv(model, effort, schema string) []string {
	argv := []string{"agy", "--input-format", "stream-json", "--output-format", "stream-json", "--disable-slash-commands", "--model", model}
	if effort != "default" {
		argv = append(argv, "--effort", effort)
	}
	return append(argv, "--json-schema", schema, "--settings", agyReviewSettings)
}

// Run the readiness handshake inside the sandbox. Only the runner can release
// the provider after recording the process and checking cancellation.
const agySandboxLaunch = `
	printf '\001' || exit 1
	IFS= read -r approval && [ "$approval" = go ] || exit 1
	exec "$@"
`

func agySandboxArgv(o Options, argv []string, scratch, platform, sandbox string) ([]string, error) {
	unavailable := sandboxUnavailable("agy")
	if platform != "darwin" || sandbox == "" {
		return nil, unavailable
	}
	resolved, err := pathutil.RealPath(scratch)
	if err != nil {
		return nil, unavailable
	}
	rawHome, hasHome := o.LookupEnv("HOME")
	home, err := runtimeenv.PythonHome(rawHome, hasHome, runtimeenv.AccountHome)
	if err != nil || !agyScratchAllowed(o.Worktree, home, resolved, scratch) {
		return nil, unavailable
	}
	quoted, err := pyjson.Encode(resolved, pyjson.ASCII)
	if err != nil {
		return nil, unavailable
	}
	profile := `(version 1)(allow default)(deny file-write*)(allow file-write* (literal "/dev/null") (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+$") (subpath ` + string(quoted) + `))`
	if o.PlanningCompetition {
		profile, err = o.maskPlanningSecrets(profile)
		if err != nil {
			return nil, unavailable
		}
	}
	return append([]string{sandbox, "-p", profile, "/bin/sh", "-c", agySandboxLaunch, "agy-sandbox"}, argv...), nil
}

func agyScratchAllowed(worktree, home, resolved, scratch string) bool {
	// Reject a replaced scratch entry and compare filesystem identities so
	// alternate spellings on case-insensitive volumes cannot bypass the check.
	info, err := os.Lstat(scratch)
	if err != nil || !info.IsDir() {
		return false
	}
	tree, err := os.Stat(worktree)
	if err != nil {
		return false
	}
	gemini, err := os.Stat(pathutil.Join(worktree, home, ".gemini"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	for dir := resolved; ; dir = filepath.Dir(dir) {
		ancestor, err := os.Stat(dir)
		if err != nil || os.SameFile(ancestor, tree) || gemini != nil && os.SameFile(ancestor, gemini) {
			return false
		}
		if dir == resolved && !os.SameFile(ancestor, info) {
			return false
		}
		if dir == "/" {
			return true
		}
	}
}
