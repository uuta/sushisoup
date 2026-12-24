package reviewprocess

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestAgyCLIArgv(t *testing.T) {
	require.JSONEq(t, `{
		"agentMode":"","enableTerminalSandbox":false,"toolPermission":"request-review",
		"artifactReviewPolicy":"always-proceed","notifications":false,"showFeedbackSurvey":false,"historySize":0,
		"permissions":{
			"allow":["read_file(*)","command(git show)","command(git diff)","command(git log)","command(git status)"],
			"deny":["write_file(*)","read_url(*)","execute_url(*)","download_url(*)","mcp(*)"]
		}
	}`, agyReviewSettings)
	schema := filepath.Join(t.TempDir(), "schema.json")
	require.NoError(t, os.WriteFile(schema, []byte(`{"type":"object"}`), 0600))
	for _, tc := range []struct {
		effort string
		extra  []string
	}{{"default", nil}, {"high", []string{"--effort", "high"}}} {
		argv, err := CLIArgv("agy", "gemini-4-carbon", tc.effort, schema)
		require.NoError(t, err)
		want := []string{"agy", "--input-format", "stream-json", "--output-format", "stream-json", "--disable-slash-commands", "--model", "gemini-4-carbon"}
		want = append(want, tc.extra...)
		want = append(want, "--json-schema", `{"type":"object"}`, "--settings", agyReviewSettings)
		require.Equal(t, want, argv)
	}
	_, err := CLIArgv("agy", "gemini-4-carbon", "default", schema+".missing")
	require.True(t, reviewprotocol.IsClass(err, reviewprotocol.ClassFileNotFoundError), "%v", err)
	require.NoError(t, os.WriteFile(schema, []byte{0xff}, 0600))
	_, err = CLIArgv("agy", "gemini-4-carbon", "default", schema)
	require.True(t, reviewprotocol.IsClass(err, reviewprotocol.ClassUnicodeDecodeError), "%v", err)
}

func TestAgyProviderPrompt(t *testing.T) {
	root := t.TempDir()
	tips := filepath.Join(root, "app", "provider_tips")
	require.NoError(t, os.MkdirAll(tips, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(tips, "agy.txt"), []byte("provider tips"), 0600))
	prompt, err := ProviderPrompt(root, "review", "agy", "")
	require.NoError(t, err)
	require.Equal(t, "review\n\nprovider tips\n\n"+agyToolLimit, prompt)
}

func TestAgySandboxArgv(t *testing.T) {
	o := modelOptions(t, "agy")
	scratchParent := t.TempDir()
	scratch, err := os.MkdirTemp(scratchParent, "scratch-")
	require.NoError(t, err)
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(scratchParent, alias))
	resolved, err := pathutil.RealPath(scratch)
	require.NoError(t, err)
	profile := `(version 1)(allow default)(deny file-write*)(allow file-write* (literal "/dev/null") (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+$") (subpath "` + resolved + `"))`
	argv := []string{"agy"}
	wrapped, err := agySandboxArgv(o, argv, filepath.Join(alias, filepath.Base(scratch)), "darwin", "/usr/bin/sandbox-exec")
	require.NoError(t, err)
	require.Equal(t, []string{"/usr/bin/sandbox-exec", "-p", profile, "/bin/sh", "-c", agySandboxLaunch, "agy-sandbox", "agy"}, wrapped)
}

func TestAgyCompetitionDarwinMasksRuntimeEnv(t *testing.T) {
	o := modelOptions(t, "agy")
	home := t.TempDir()
	explicit := filepath.Join(home, "explicit.env")
	loaded := filepath.Join(home, "loaded.env")
	require.NoError(t, os.WriteFile(loaded, []byte("PLACEHOLDER=fixture\n"), 0600))
	info, err := os.Stat(loaded)
	require.NoError(t, err)
	o.Engine = "agy"
	o.PlanningCompetition = true
	o.RuntimeEnvFile = &runtimeenv.FileIdentity{Path: loaded, Info: info}
	env := map[string]string{"HOME": home, runtimeenv.FileKey: explicit}
	o.LookupEnv = func(key string) (string, bool) {
		value, present := env[key]
		return value, present
	}
	argv, err := agySandboxArgv(o, []string{"agy"}, t.TempDir(), "darwin", "/usr/bin/sandbox-exec")
	require.NoError(t, err)
	for _, path := range []string{filepath.Join(home, ".config/sushisoup/env"), explicit, loaded} {
		resolved, err := pathutil.RealPath(path)
		require.NoError(t, err)
		quoted, err := pyjson.Encode(resolved, pyjson.ASCII)
		require.NoError(t, err)
		require.Contains(t, argv[2], "(deny file-read* (literal "+string(quoted)+"))")
	}
	o.RuntimeEnvFile = &runtimeenv.FileIdentity{}
	_, err = agySandboxArgv(o, []string{"agy"}, t.TempDir(), "darwin", "/usr/bin/sandbox-exec")
	require.Equal(t, "agy_read_only_sandbox_unavailable", codeOf(err))
}

func TestAgyRunnerFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, platform, sandbox string }{
		{"unsupported", "unsupported", ""},
		{"missing_bwrap", "linux", ""},
		{"launch_mount_probe", "linux", "/bin/false"},
		{"missing_sandbox_exec", "darwin", ""},
		{"sandbox_exec_init_failure", "darwin", "/bin/false"},
		{"sandbox_exec_start_failure", "darwin", "/nonexistent/sandbox-exec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := modelOptions(t, "clean")
			o.Engine = "agy"
			scratchParent := t.TempDir()
			lookup := o.LookupEnv
			o.LookupEnv = func(name string) (string, bool) {
				if name == "TMPDIR" {
					return scratchParent, true
				}
				return lookup(name)
			}
			o.OnStarted = func(int, int) error { t.Fatal("started without a verified sandbox"); return nil }
			_, err := new(Runner).run(o, tc.platform, func() string { return tc.sandbox })
			require.Equal(t, "agy_read_only_sandbox_unavailable", codeOf(err))
		})
	}
}

func TestAgyDarwinWaitsForProcessRecording(t *testing.T) {
	o := modelOptions(t, "clean")
	o.Engine = "agy"
	scratchParent := t.TempDir()
	lookup := o.LookupEnv
	o.LookupEnv = func(name string) (string, bool) {
		if name == "TMPDIR" {
			return scratchParent, true
		}
		return lookup(name)
	}
	wrapper := filepath.Join(t.TempDir(), "sandbox-exec")
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\nshift 2\nexec \"$@\"\n"), 0700))
	provider := filepath.Join(o.Worktree, "agy")
	started := provider + ".started"
	require.NoError(t, os.WriteFile(provider, []byte("#!/bin/sh\n: > \"$0.started\"\n"), 0700))
	o.Argv = []string{"agy"}
	refused := errors.New("process record refused")
	o.OnStarted = func(pid, pgid int) error {
		require.Positive(t, pid)
		require.Equal(t, pid, pgid)
		require.NoFileExists(t, started)
		return refused
	}
	_, err := new(Runner).run(o, "darwin", func() string { return wrapper })
	require.ErrorIs(t, err, refused)
	require.NoFileExists(t, started)
}

func TestAgyDarwinScratchOverlap(t *testing.T) {
	for _, protected := range []string{"worktree", "gemini_alias"} {
		t.Run(protected, func(t *testing.T) {
			o := modelOptions(t, "clean")
			o.Engine = "agy"
			home := t.TempDir()
			parent := o.Worktree
			if protected == "gemini_alias" {
				gemini := filepath.Join(home, ".gemini")
				require.NoError(t, os.Mkdir(gemini, 0700))
				parent = filepath.Join(t.TempDir(), "alias")
				require.NoError(t, os.Symlink(gemini, parent))
			}
			lookup := o.LookupEnv
			o.LookupEnv = func(name string) (string, bool) {
				switch name {
				case "HOME":
					return home, true
				case "TMPDIR":
					return parent, true
				default:
					return lookup(name)
				}
			}
			wrapper := filepath.Join(t.TempDir(), "sandbox-exec")
			marker := wrapper + ".started"
			require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\n: > \"$0.started\"\n"), 0700))
			o.OnStarted = func(int, int) error { t.Fatal("started with overlapping scratch"); return nil }
			_, err := new(Runner).run(o, "darwin", func() string { return wrapper })
			require.Equal(t, "agy_read_only_sandbox_unavailable", codeOf(err))
			require.NoFileExists(t, marker)
			leftover, err := filepath.Glob(filepath.Join(parent, "sushisoup-agy-*"))
			require.NoError(t, err)
			require.Empty(t, leftover)
		})
	}
}

func TestAgyRunner(t *testing.T) {
	requireReviewSandbox(t, runtime.GOOS)
	fixture, err := os.ReadFile("testdata/agy-review.jsonl")
	require.NoError(t, err)
	planning, err := pmprotocol.Schema("planning", pyjson.O())
	require.NoError(t, err)
	planningSchema, err := pyjson.Encode(planning, pyjson.CompactASCII)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, schema, result, key, want string
		validate                        func(any) error
	}{
		{"review", `{"type":"object","required":["status"]}`, clean, "status", "clean", nil},
		{"pm", string(planningSchema), `{"action":"handoff_engineer","summary":"ready","instructions":"proceed","title":null,"body":null,"human_attention_reason":null}`, "action", "handoff_engineer",
			func(v any) error { _, err := pmprotocol.Validate("planning", v, pyjson.O()); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := modelOptions(t, "agy")
			o.Engine, o.Prompt, o.Validate = "agy", "review\n日本語 \"quoted\"", tc.validate
			home, scratchParent := t.TempDir(), t.TempDir()
			lookup := o.LookupEnv
			o.LookupEnv = func(name string) (string, bool) {
				switch name {
				case "HOME":
					return home, true
				case "TMPDIR":
					return scratchParent, true
				default:
					return lookup(name)
				}
			}
			require.NoError(t, os.Mkdir(filepath.Join(home, ".gemini"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(home, "public.txt"), []byte("fixture\n"), 0600))
			maskProbe := ""
			o.PlanningCompetition = runtime.GOOS == "darwin" && tc.name == "pm"
			if runtime.GOOS == "linux" || o.PlanningCompetition {
				config := filepath.Join(home, ".config", "sushisoup")
				require.NoError(t, os.MkdirAll(config, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(config, "env"), []byte("fixture\n"), 0600))
				envPath, err := pathutil.RealPath(filepath.Join(home, "loaded.env"))
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(envPath, []byte("fixture\n"), 0600))
				info, err := os.Stat(envPath)
				require.NoError(t, err)
				o.RuntimeEnvFile = &runtimeenv.FileIdentity{Path: envPath, Info: info}
				maskProbe = `
for secret in "$HOME/.config/sushisoup/env" "$HOME/loaded.env"; do
  if ( IFS= read -r secret_line < "$secret" ) 2>/dev/null; then exit 24; fi
done
`
			}
			schema := filepath.Join(o.Worktree, "schema.json")
			require.NoError(t, os.WriteFile(schema, []byte(tc.schema), 0600))
			o.Argv, err = CLIArgv("agy", "gemini-4-carbon", "default", schema)
			require.NoError(t, err)
			stream := strings.Replace(string(fixture), `"structured_output":{"ok":true}`, `"structured_output":`+tc.result, 1)
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "events.jsonl"), []byte(stream), 0600))
			script := `#!/bin/sh
set -eu
[ "$#" = 13 ]
[ "$1 $2 $3 $4 $5 $6 $7" = "--input-format stream-json --output-format stream-json --disable-slash-commands --model gemini-4-carbon" ]
[ "$8" = --json-schema ]
[ "$9" = "$(/bin/cat schema.json)" ]
shift 9
[ "$1" = --settings ]
case "$2" in *'"enableTerminalSandbox":false'*) ;; *) exit 21 ;; esac
[ "$3" = --log-file ]
[ "$4" = "$TMPDIR/agy.log" ]
printf 'scratch is writable\n' > "$4"
if ( : > "$HOME/.gemini/write-probe" ) 2>/dev/null; then exit 22; fi
if ( : > worktree-write-probe ) 2>/dev/null; then exit 23; fi
[ "$(/bin/cat "$HOME/public.txt")" = fixture ]
` + maskProbe + `IFS= read -r line
[ "$line" = '{"event":"user","message":{"content":"review\n\u65e5\u672c\u8a9e \"quoted\""}}' ]
if IFS= read -r extra || [ -n "$extra" ]; then exit 25; fi
/bin/cat events.jsonl
`
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "agy"), []byte(script), 0700))
			var events []any
			o.OnEvent = func(event *pyjson.Object) error {
				events = append(events, event.Get("event"))
				return nil
			}
			result, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
			require.Equal(t, tc.want, result.(*pyjson.Object).Get(tc.key))
			require.Equal(t, []any{"init", "step_update", "step_update", "step_update", "result"}, events)
			require.NoFileExists(t, filepath.Join(home, ".gemini", "write-probe"))
			require.NoFileExists(t, filepath.Join(o.Worktree, "worktree-write-probe"))
		})
	}
}

func TestAgyEventFailures(t *testing.T) {
	success := `{"event":"result","result":{"status":"SUCCESS","structured_output":` + clean + `}}`
	for _, tc := range []struct {
		name, stream, want string
		exit               int
	}{
		{"provider_failure", `{"event":"result","result":{"status":"ERROR","response":"","error":"failed","usage":{}}}`, "provider_failure", 1},
		{"missing_terminal", `{"event":"step_update"}`, "missing_or_duplicate_terminal", 0},
		{"duplicate_terminal", success + "\n" + success, "missing_or_duplicate_terminal", 0},
		{"missing_output", `{"event":"result","result":{"status":"SUCCESS","response":"cannot return output"}}`, "invalid_final_result", 0},
		{"null_output", `{"event":"result","result":{"status":"SUCCESS","structured_output":null}}`, "invalid_final_result", 0},
		{"invalid_output", `{"event":"result","result":{"status":"SUCCESS","structured_output":{"status":true}}}`, "invalid_final_result", 0},
		{"malformed_result", `{"event":"result","result":[]}`, "malformed_stream", 0},
		{"nonzero", success, "nonzero_exit", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := eventResult{engine: "agy"}
			for _, line := range strings.Split(tc.stream, "\n") {
				_, err := p.accept([]byte(line))
				if tc.want == "malformed_stream" {
					require.Equal(t, tc.want, codeOf(err))
					return
				}
				require.NoError(t, err)
			}
			_, err := p.finish(tc.exit)
			require.Equal(t, tc.want, codeOf(err))
		})
	}
}
