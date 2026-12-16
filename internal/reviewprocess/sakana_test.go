package reviewprocess

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

const sakanaTitle = `<!--pragma[@std/session-title] {"title":"Commit count"}-->`

func sakanaStream(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/sakana-review.jsonl")
	require.NoError(t, err)
	return string(raw)
}

func TestSakanaEvents(t *testing.T) {
	stream := strings.TrimSuffix(sakanaStream(t), "\n")
	items, terminal, _ := strings.Cut(stream, "\n{\"type\":\"turn.completed\"")
	terminal = `{"type":"turn.completed"` + terminal
	messageWithComment, err := pyjson.Encode(pyjson.O("title", sakanaTitle), pyjson.CompactASCII)
	require.NoError(t, err)
	withMessage := func(message string) string {
		event, err := pyjson.Encode(pyjson.O("type", "item.completed", "item",
			pyjson.O("type", "agent_message", "text", message)), pyjson.CompactASCII)
		require.NoError(t, err)
		return items + "\n" + string(event) + "\n" + terminal
	}
	for _, tc := range []struct {
		name, stream, result, code string
		exit                       int
	}{
		{"interim and trailing title", stream, `{"ok":false,"count":1}`, "", 0},
		{"title inside a JSON string", withMessage(string(messageWithComment)), string(messageWithComment), "", 0},
		{"title inside a JSON string and at end", withMessage(string(messageWithComment) + "\n" + sakanaTitle), string(messageWithComment), "", 0},
		{"other trailing comment", withMessage(`{"ok":true}<!--other-->`), "", "invalid_final_result", 0},
		{"title followed by other text", withMessage(`{"ok":true}` + sakanaTitle + "<!--other-->"), "", "invalid_final_result", 0},
		{"provider failure before thread starts", `{"error":{"message":"api error 404"},"type":"turn.failed"}`, "", "provider_failure", 1},
		{"missing terminal", items, "", "missing_or_duplicate_terminal", 0},
		{"duplicate terminal", stream + "\n" + terminal, "", "missing_or_duplicate_terminal", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usages []Usage
			parser := eventResult{engine: "sakana", validate: func(any) error { return nil }, onUsage: func(u Usage) { usages = append(usages, u) }}
			for _, line := range strings.Split(tc.stream, "\n") {
				_, err := parser.accept([]byte(line))
				require.NoError(t, err)
			}
			result, err := parser.finish(tc.exit)
			if tc.code != "" {
				require.Equal(t, tc.code, codeOf(err))
				return
			}
			require.NoError(t, err)
			want, err := pyjson.Decode([]byte(tc.result))
			require.NoError(t, err)
			require.Equal(t, want, result)
			require.Equal(t, []Usage{{InputFresh: 8885, CacheRead: 10, CacheWrite: 0, Output: 581, Reasoning: new(int64)}}, usages)
		})
	}
}

func TestSakanaRunner(t *testing.T) {
	requireReviewSandbox(t, "linux")
	stream := sakanaStream(t)
	planning, err := pmprotocol.Schema("planning", pyjson.O())
	require.NoError(t, err)
	schema, err := pyjson.Encode(planning, pyjson.CompactASCII)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, schema, result, key, value string
		validate                         func(any) error
	}{
		{"review", `{"type":"object","required":["status"]}`, clean, "status", "clean", nil},
		{"planning", string(schema), `{"action":"handoff_engineer","summary":"ready","instructions":"proceed","title":null,"body":null,"human_attention_reason":null}`, "action", "handoff_engineer",
			func(v any) error { _, err := pmprotocol.Validate("planning", v, pyjson.O()); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := modelOptions(t, "clean")
			serviceDir, err := os.MkdirTemp("/var/tmp", "sushisoup-sakana-mask-")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(serviceDir)) })
			o.ServiceDir = serviceDir
			accountHome := t.TempDir()
			relativeHome := "provider-home"
			home := filepath.Join(accountHome, relativeHome)
			if tc.name == "review" {
				relativeHome = "link/../provider-home"
				target := filepath.Join(accountHome, "target", "child")
				require.NoError(t, os.MkdirAll(target, 0700))
				require.NoError(t, os.Symlink(target, filepath.Join(accountHome, "link")))
				home = filepath.Join(accountHome, "target", "provider-home")
				for _, root := range []string{o.ServiceDir, o.Worktree} {
					require.NoError(t, os.Mkdir(filepath.Join(root, "link"), 0700))
				}
			}
			require.NoError(t, os.MkdirAll(home, 0700))
			decoy := filepath.Join(o.Worktree, "provider-home", ".sakana")
			require.NoError(t, os.MkdirAll(decoy, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(decoy, "fixture.txt"), []byte("branch fixture\n"), 0600))
			explicitEnv := filepath.Join(o.ServiceDir, "explicit.env")
			runnerFiles := []string{explicitEnv}
			for _, root := range []string{filepath.Join(o.ServiceDir, "provider-home"), filepath.Dir(decoy), home} {
				for _, config := range []string{"sushisoup", "u-agents"} {
					runnerFiles = append(runnerFiles, filepath.Join(root, ".config", config, "env"))
				}
			}
			for _, file := range runnerFiles {
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
				require.NoError(t, os.WriteFile(file, []byte("SYNTHETIC_SECRET=fixture\n"), 0600))
			}
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "runner-env-paths.txt"),
				[]byte(strings.Join(runnerFiles, "\n")+"\n"), 0600))
			resolvedHome, err := filepath.EvalSymlinks(home)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "expected-home"), []byte(resolvedHome), 0600))
			env, err := runtimeenv.Resolve(func() (string, error) { return o.ServiceDir, nil },
				[]string{"HOME=" + relativeHome, runtimeenv.FileKey + "=" + explicitEnv}, func() (string, error) { return accountHome, nil })
			require.NoError(t, err)
			o.SakanaHome = env.SakanaHome
			o.RuntimeEnvFile = env.LoadedFile()
			lookup := o.LookupEnv
			o.LookupEnv = func(name string) (string, bool) {
				switch name {
				case "HOME":
					return relativeHome, true
				case runtimeenv.FileKey:
					return env.ChildLookup(name)
				case "SAKANA_HOME":
					t.Error("runner must not read SAKANA_HOME")
					return "/custom/sakana", true
				case "SAKANA_MIDDLEWARE":
					return "1", true
				default:
					return lookup(name)
				}
			}
			o.Engine, o.Validate = "sakana", tc.validate
			schemaPath := filepath.Join(o.Worktree, "schema.json")
			require.NoError(t, os.WriteFile(schemaPath, []byte(tc.schema), 0600))
			o.Argv, err = CLIArgv("sakana", "fugu-max", "high", schemaPath)
			require.NoError(t, err)
			o.Prompt, err = ProviderPrompt("", "Review 日本語", "sakana", schemaPath)
			require.NoError(t, err)
			require.Contains(t, o.Prompt, "git status")
			require.True(t, strings.HasSuffix(o.Prompt, tc.schema))
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "prompt.txt"), []byte(o.Prompt), 0600))
			events := strings.Replace(stream, pyjsonString(t, `{"ok":false,"count":1}`+"\n\n"+sakanaTitle), pyjsonString(t, tc.result+"\n\n"+sakanaTitle), 1)
			require.NotEqual(t, stream, events)
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "events.jsonl"), []byte(events), 0600))
			for _, root := range []string{o.Worktree, home} {
				dir := filepath.Join(root, ".sakana")
				require.NoError(t, os.Mkdir(dir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("preserve me\n"), 0600))
			}
			script := `#!/bin/sh
set -eu
[ "$#" = 11 ]
[ "$*" = "exec --json --permission-mode read-only --deny-network --no-web-search --model fugu-max --effort high -" ]
[ "$SAKANA_MIDDLEWARE" = 0 ]
[ "${SAKANA_HOME+x}" = "" ]
[ "$HOME" = "$(/bin/cat expected-home)" ]
[ -z "$SUSHISOUP_ENV_FILE" ]
while IFS= read -r path; do
  if [ ! -c "$path" ]; then
    printf 'runner environment fixture was not masked: %s\n' "$path" >&2
    exit 26
  fi
done < runner-env-paths.txt
[ "$(/bin/cat provider-home/.sakana/fixture.txt)" = "branch fixture" ]
/usr/bin/cmp prompt.txt -
for dir in .sakana "$HOME/.sakana"; do
  [ "$(/bin/cat "$dir/fixture.txt")" = "preserve me" ]
  if /bin/mkdir "$dir/sessions" 2>/dev/null; then exit 21; fi
  if /bin/sh -c ': > "$1/fixture.txt"' _ "$dir" 2>/dev/null; then exit 22; fi
  if /bin/rm "$dir/fixture.txt" 2>/dev/null; then exit 23; fi
done
if ( : > worktree-write-probe ) 2>/dev/null; then exit 24; fi
printf 'scratch is writable\n' > "$TMPDIR/probe"
/bin/cat events.jsonl
`
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "sakana"), []byte(script), 0700))
			result, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
			require.Equal(t, tc.value, result.(*pyjson.Object).Get(tc.key))
			for _, root := range []string{o.Worktree, home} {
				dir := filepath.Join(root, ".sakana")
				require.NoDirExists(t, filepath.Join(dir, "sessions"))
				value, err := os.ReadFile(filepath.Join(dir, "fixture.txt"))
				require.NoError(t, err)
				require.Equal(t, "preserve me\n", string(value))
			}
			require.NoFileExists(t, filepath.Join(o.Worktree, "worktree-write-probe"))
		})
	}
}

func pyjsonString(t *testing.T, value string) string {
	t.Helper()
	raw, err := pyjson.Encode(value, pyjson.CompactASCII)
	require.NoError(t, err)
	return string(raw)
}

func TestSakanaRunnerFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, platform, sandbox string }{
		{"macOS", "darwin", "/bin/true"},
		{"missing bubblewrap", "linux", ""},
		{"failed preflight", "linux", "/bin/false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := modelOptions(t, "clean")
			o.Engine, o.Argv = "sakana", []string{"sakana"}
			home := t.TempDir()
			o.SakanaHome = func() (string, error) { return home, nil }
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "sakana"), []byte("#!/bin/sh\n: > sakana.started\n"), 0700))
			o.OnStarted = func(int, int) error {
				t.Error("runner recorded startup without a verified sandbox")
				return nil
			}
			_, err := new(Runner).run(o, tc.platform, func() string { return tc.sandbox })
			require.Equal(t, "sakana_read_only_sandbox_unavailable", codeOf(err))
			require.NoFileExists(t, filepath.Join(o.Worktree, "sakana.started"))
		})
	}
}

func TestSakanaRunnerUnavailableOwnerHome(t *testing.T) {
	requireReviewSandbox(t, "linux")
	for _, scenario := range []string{"account home unavailable", "empty HOME", "home missing", "home in worktree", "configuration in worktree"} {
		t.Run(scenario, func(t *testing.T) {
			o := modelOptions(t, "clean")
			o.Engine, o.Argv = "sakana", []string{"sakana"}
			ownerDir, home := t.TempDir(), "relative-home"
			accountHome := func() (string, error) { return ownerDir, nil }
			switch scenario {
			case "account home unavailable":
				accountHome = func() (string, error) { return "", errors.New("account home unavailable") }
			case "empty HOME":
				home = ""
			case "home in worktree":
				home = o.Worktree
			case "configuration in worktree":
				require.NoError(t, os.Mkdir(filepath.Join(ownerDir, home), 0700))
				require.NoError(t, os.Symlink(o.Worktree, filepath.Join(ownerDir, home, ".sakana")))
			}
			env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, runtimeenv.FileKey + "="}, accountHome)
			require.NoError(t, err)
			o.SakanaHome = env.SakanaHome
			o.OnStarted = func(int, int) error {
				t.Error("runner recorded startup without an owner-controlled home")
				return nil
			}
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, "sakana"), []byte("#!/bin/sh\nprintf 'provider started\\n' >&2\n"), 0700))
			_, err = new(Runner).Run(o)
			require.Equal(t, "sakana_read_only_sandbox_unavailable", codeOf(err))
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NotContains(t, string(stderr), "provider started")
		})
	}
}
