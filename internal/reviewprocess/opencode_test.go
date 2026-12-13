package reviewprocess

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func opencodeStream() string {
	return `{"type":"step_start"}
{"type":"text","part":{"type":"text","text":"intermediate commentary"}}
{"type":"tool_use","part":{"tool":"read","state":{"status":"completed"}}}
{"type":"step_finish","part":{"reason":"tool-calls","cost":0,"tokens":{"input":255,"output":53,"reasoning":110,"cache":{"read":2932,"write":7}}}}
` + fmt.Sprintf("{\"type\":\"text\",\"part\":{\"type\":\"text\",\"text\":%q}}\n", clean) + `{"type":"step_finish","part":{"reason":"stop","tokens":{"input":302,"output":20,"reasoning":13,"cache":{"read":3572,"write":0}}}}
`
}

func TestOpencodeEvents(t *testing.T) {
	var usages []Usage
	p := eventResult{engine: "opencode", onUsage: func(u Usage) { usages = append(usages, u) }}
	for _, line := range strings.Split(strings.TrimSpace(opencodeStream()), "\n") {
		_, err := p.accept([]byte(line))
		require.NoError(t, err)
	}
	result, err := p.finish(0)
	require.NoError(t, err)
	require.Equal(t, "clean", result.(*pyjson.Object).Get("status"))
	require.Equal(t, []Usage{
		{InputFresh: 255, CacheRead: 2932, CacheWrite: 7, Output: 163, Reasoning: usageInt(110)},
		{InputFresh: 557, CacheRead: 6504, CacheWrite: 7, Output: 196, Reasoning: usageInt(123)},
	}, usages)
}

func TestOpencodeFailures(t *testing.T) {
	stop := `{"type":"step_finish","part":{"reason":"stop"}}`
	for _, tc := range []struct {
		name, stream, want string
		code               int
	}{
		{"provider", `{"type":"error","error":{"type":"provider.no-route","message":"failed"}}`, "provider_failure", 1},
		{"missing", `{"type":"step_finish","part":{"reason":"tool-calls"}}`, "missing_or_duplicate_terminal", 0},
		{"duplicate", stop + "\n" + stop, "missing_or_duplicate_terminal", 0},
		{"invalid", stop + "\n" + `{"type":"text","part":{"text":"{}"}}`, "invalid_final_result", 0},
		{"invalid-last", opencodeStream() + `{"type":"text","part":{"text":"not json"}}`, "invalid_final_result", 0},
		{"nonzero", stop, "nonzero_exit", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := eventResult{engine: "opencode"}
			for _, line := range strings.Split(strings.TrimSpace(tc.stream), "\n") {
				_, err := p.accept([]byte(line))
				require.NoError(t, err)
			}
			_, err := p.finish(tc.code)
			require.Equal(t, tc.want, codeOf(err))
		})
	}
	// Preserve the existing nonzero-first order for other providers.
	for _, engine := range []string{"codex", "claude"} {
		p := eventResult{engine: engine, failed: true}
		_, err := p.finish(1)
		require.Equal(t, "nonzero_exit", codeOf(err))
	}
}

func TestOpencodeSandbox(t *testing.T) {
	root := t.TempDir()
	argv, err := CLIArgv("opencode", "anthropic/model", "high", "unused")
	require.NoError(t, err)
	require.Equal(t, []string{"opencode", "run", "--standalone", "--format", "json", "--archived", "--agent", "sushisoup-review", "-m", "anthropic/model#high"}, argv)
	wrapped, err := opencodeSandboxArgv(argv, filepath.Join(root, "scratch"), root, "darwin", true)
	require.NoError(t, err)
	resolved, err := pathutil.RealPath(root)
	require.NoError(t, err)
	require.Equal(t, `(version 1)(allow default)(deny file-write*)(allow file-write*(subpath "`+resolved+`/scratch")(subpath "`+resolved+`/.local/share/opencode")(subpath "`+resolved+`/.local/state/opencode")(subpath "`+resolved+`/.cache/opencode"))`, wrapped[2])
	require.Equal(t, []string{"/usr/bin/sandbox-exec", "-p"}, wrapped[:2])
	require.Equal(t, argv, wrapped[3:])
	for _, tc := range []struct {
		platform  string
		available bool
	}{{"linux", true}, {"darwin", false}} {
		_, err := opencodeSandboxArgv(argv, root, root, tc.platform, tc.available)
		require.Equal(t, "opencode_read_only_sandbox_unavailable", codeOf(err))
	}
}

func TestOpencodeRunner(t *testing.T) {
	requireReviewSandbox(t, runtime.GOOS)
	o := sandboxModelOptions(t, "opencode")
	// PATH resolves a fake executable, never a model installation.
	fake := filepath.Join(o.Worktree, "opencode")
	binary := o.Argv[0]
	shellQuote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	script := "#!/bin/sh\n[ \"$*\" = 'run --standalone --format json --archived --agent sushisoup-review -m anthropic/model#high' ] || exit 11\nexec " + shellQuote(binary) + " -test.run=^TestProcessHelper$ -- --review-helper opencode\n"
	require.NoError(t, os.WriteFile(fake, []byte(script), 0700))
	var err error
	o.Argv, err = CLIArgv("opencode", "anthropic/model", "high", "unused")
	require.NoError(t, err)
	var usage Usage
	o.OnUsage = func(u Usage) { usage = u }
	result, err := new(Runner).Run(o)
	require.NoError(t, err)
	require.Equal(t, "clean", result.(*pyjson.Object).Get("status"))
	require.Equal(t, int64(196), usage.Output)
	// Config and scratch are per-call and removed on completion.
	files, err := filepath.Glob(filepath.Join(o.Worktree, "sushisoup-opencode-*"))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestOpencodeConfigPermissions(t *testing.T) {
	require.JSONEq(t, `{"update":"disable","agents":{"sushisoup-review":{"mode":"primary","permissions":[
 {"action":"*","resource":"*","effect":"deny"},
 {"action":"read","resource":"*","effect":"allow"},
 {"action":"grep","resource":"*","effect":"allow"},
 {"action":"glob","resource":"*","effect":"allow"},
 {"action":"shell","resource":"git show *","effect":"allow"},
 {"action":"shell","resource":"git diff *","effect":"allow"},
 {"action":"shell","resource":"git log *","effect":"allow"},
 {"action":"shell","resource":"git status *","effect":"allow"}
 ]}}}`, opencodeReviewConfig)
}

func TestOpencodeRunnerFailsClosed(t *testing.T) {
	o := modelOptions(t, "opencode")
	o.Engine = "opencode"
	lookup := o.LookupEnv
	// A missing sandbox prerequisite must never start an unsandboxed child.
	o.LookupEnv = func(key string) (string, bool) {
		if key == "HOME" {
			return "", false
		}
		return lookup(key)
	}
	o.OnStarted = func(int, int) error { t.Fatal("started without sandbox prerequisites"); return nil }
	_, err := new(Runner).Run(o)
	require.Equal(t, "opencode_read_only_sandbox_unavailable", codeOf(err))
}
