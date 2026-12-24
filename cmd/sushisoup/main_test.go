package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/version"
)

type fakeSchema struct {
	version int
	dirty   bool
	err     error
}

func (f fakeSchema) Schema(context.Context) (int, bool, error) { return f.version, f.dirty, f.err }
func (f fakeSchema) Close()                                    {}
func identity(key string) string {
	switch key {
	case "SUSHISOUP_DATABASE_URL":
		return "postgres://secret-value@localhost/db"
	case "SUSHISOUP_RUNNER_ID":
		return "actual-runner"
	case "SUSHISOUP_MACHINE_ID":
		return "actual-machine"
	}
	return ""
}
func TestDoctor(t *testing.T) {
	expected := sushisoup.ExpectedSchemaVersion()
	noMissingTools := func() []string { return nil }
	for _, tc := range []struct {
		name       string
		schema     fakeSchema
		get        func(string) string
		want       int
		wantOutput string
		wantOpen   bool
	}{
		{"current", fakeSchema{version: expected}, identity, 0, "dirty=false", true},
		{"behind", fakeSchema{version: expected - 1}, identity, 1, "doctor: schema version mismatch (run 'sushisoup db migrate')", true},
		{"ahead", fakeSchema{version: expected + 1}, identity, 1, "doctor: schema version mismatch (run 'sushisoup db migrate')", true},
		{"dirty", fakeSchema{version: expected, dirty: true}, identity, 1, "doctor: schema is dirty", true},
		{"query-error", fakeSchema{err: errors.New("secret-value")}, identity, 1, "doctor: schema check failed (ensure migrations are initialized with 'sushisoup db migrate')", true},
		{"missing", fakeSchema{}, func(string) string { return "" }, 1, "doctor: SUSHISOUP_DATABASE_URL is required and must be non-empty", false},
		{"placeholder", fakeSchema{}, func(k string) string {
			if k == "SUSHISOUP_DATABASE_URL" {
				return "postgres://change_me_user:secret-value@localhost/db"
			}
			return identity(k)
		}, 1, "doctor: SUSHISOUP_DATABASE_URL still uses placeholder credentials; edit ~/.config/sushisoup/env", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			opened := false
			got := doctor(context.Background(), &b, tc.get, noMissingTools, func(context.Context) (schemaStore, error) { opened = true; return tc.schema, nil })
			if got != tc.want || !strings.Contains(b.String(), tc.wantOutput) {
				t.Fatalf("exit=%d: %s", got, b.String())
			}
			if strings.Contains(b.String(), "secret-value") {
				t.Fatal("secret leaked")
			}
			if opened != tc.wantOpen {
				t.Fatalf("connection attempted=%t, want %t", opened, tc.wantOpen)
			}
		})
	}
	var b bytes.Buffer
	if got := doctor(context.Background(), &b, identity, noMissingTools, func(context.Context) (schemaStore, error) { return nil, errors.New("secret-value") }); got != 1 || b.String() != "doctor: database connection failed (check SUSHISOUP_DATABASE_URL and ensure PostgreSQL 17 is running)\n" {
		t.Fatal(b.String())
	}
}

func TestDoctorRedactsEnvironmentLoadError(t *testing.T) {
	var b bytes.Buffer
	load := func() (runtimeenv.Environment, error) {
		return runtimeenv.Environment{}, errors.New("secret-value")
	}
	if got := runWithEnvironment([]string{"doctor"}, load, &b, &b); got != 1 || b.String() != "doctor: invalid environment configuration\n" {
		t.Fatalf("exit=%d: %s", got, b.String())
	}
}

func TestDoctorReportsPlaceholderBeforeBlankIdentity(t *testing.T) {
	const want = "doctor: SUSHISOUP_DATABASE_URL still uses placeholder credentials; edit ~/.config/sushisoup/env\n"
	for _, key := range []string{"SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID"} {
		t.Run(key, func(t *testing.T) {
			load := fixtureLoader(t.TempDir(), runtimeenv.FileKey+"=",
				"SUSHISOUP_RUNNER_ID=actual-runner",
				"SUSHISOUP_MACHINE_ID=actual-machine",
				"SUSHISOUP_DATABASE_URL=postgres://secret-value@localhost/cHaNgE_mE_DB",
				key+"=",
			)
			var b bytes.Buffer
			if got := runWithEnvironment([]string{"doctor"}, load, &b, &b); got != 1 || b.String() != want {
				t.Fatalf("exit=%d: %s", got, b.String())
			}
		})
	}
}

func TestCLI(t *testing.T) {
	run := isolatedRun(t)
	for _, args := range [][]string{nil, {"unknown"}} {
		var b bytes.Buffer
		if run(args, &b, &b) != 2 || !strings.Contains(b.String(), "usage:") {
			t.Fatal(b.String())
		}
	}
	for _, commit := range []string{"unknown", "abc123"} {
		old := version.Commit
		version.Commit = commit
		var b bytes.Buffer
		code := run([]string{"version"}, &b, &b)
		version.Commit = old
		if code != 0 || b.String() != commit+"\n" {
			t.Fatal(b.String())
		}
	}
}

func TestResumeHelp(t *testing.T) {
	run := isolatedRun(t)
	var b bytes.Buffer
	code := run([]string{"resume", "--help"}, &b, &b)
	if code != 0 || !strings.Contains(b.String(), "sushisoup resume <owner/repo>#<issue> [--reset-fix-rounds] [--reason <text>]") {
		t.Fatalf("exit=%d: %s", code, b.String())
	}
}

func TestSliceCLI(t *testing.T) {
	requireSliceSandbox(t)
	temp, err := os.MkdirTemp("/var/tmp", "sushisoup-slice-cli-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(temp)) })
	root, err := filepath.EvalSymlinks(temp)
	require.NoError(t, err)
	checkout := filepath.Join(root, "checkout")
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{checkout, home, bin, filepath.Join(home, ".codex"), filepath.Join(root, "github"),
		filepath.Join(home, ".config", "gh"), filepath.Join(home, ".config", "sushisoup")} {
		require.NoError(t, os.MkdirAll(dir, 0700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte("fixture-login"), 0600))
	for _, file := range []string{
		filepath.Join(root, "github", "hosts.yml"),
		filepath.Join(home, ".config", "gh", "hosts.yml"),
		filepath.Join(home, ".config", "sushisoup", "env"),
		filepath.Join(root, "pgpass"),
		filepath.Join(root, "owner-env"),
	} {
		require.NoError(t, os.WriteFile(file, []byte("FIXTURE_SECRET=fixture-secret"), 0600))
	}
	git := func(args ...string) string {
		t.Helper()
		raw, err := exec.Command("git", append([]string{"-C", checkout}, args...)...).CombinedOutput()
		require.NoError(t, err, string(raw))
		return string(raw)
	}
	git("init", "-q")
	config := filepath.Join(root, "repositories.yml")
	require.NoError(t, os.WriteFile(config, fmt.Appendf(nil, `repositories:
- full_name: owner/repo
  workspace_root: %q
  default_branch: main
  main_checkout_path: %q
`, root, checkout), 0600))

	writeScript := func(name, script string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nset -eu\n"+script), 0700))
	}
	trace := filepath.Join(root, "gh.trace")
	promptTest := filepath.Join(root, "plan.jsonl")
	networkProbe := ""
	if runtime.GOOS == "linux" {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, listener.Close()) })
		port := listener.Addr().(*net.TCPAddr).Port
		networkProbe = fmt.Sprintf(`
		# The provider must reach its API. A nested tool namespace must not
		# connect to the same listener or recover the masked credentials.
		/usr/bin/timeout 2 /bin/bash -c 'exec 3<>/dev/tcp/127.0.0.1/$1' probe %d
		/usr/bin/bwrap --unshare-user --unshare-pid --unshare-net --die-with-parent \
			--ro-bind / / --dev /dev --proc /proc -- /bin/sh -ec '
				if /usr/bin/timeout 2 /bin/bash -c "exec 3<>/dev/tcp/127.0.0.1/\$1" probe "$1" 2>/dev/null; then
					exit 88
				fi
				test -z "$(cat "$2" 2>/dev/null || true)"
				if (touch nested-checkout-write) 2>/dev/null; then exit 89; fi
			' probe %d '%s/github/hosts.yml'
		`, port, port, root)
	}
	writeScript("codex", fmt.Sprintf(`
test "$(pwd -P)" = '%s'
test "$1" = exec
case " $* " in *' -s read-only '*) ;; *) exit 84;; esac
case " $* " in *' approval_policy="never" '*) ;; *) exit 85;; esac
case " $* " in *' web_search="disabled" '*) ;; *) exit 86;; esac
case " $* " in *' danger-full-access '*) exit 87;; esac
test -z "${GH_TOKEN+x}${PGPASSWORD+x}${SUSHISOUP_DATABASE_URL+x}"
for file in '%s/github/hosts.yml' '%s/.config/gh/hosts.yml' '%s/.config/sushisoup/env' '%s/pgpass' '%s/owner-env'
do
  test -z "$(cat "$file" 2>/dev/null || true)"
done
%s
schema=
while [ "$#" -gt 0 ]; do
  if [ "$1" = --output-schema ]; then schema="$2"; shift; fi
  shift
done
test -r "$schema"
case "$schema" in '%s'/*) exit 80;; esac
prompt=$(cat)
case "$prompt" in
  *'Add behavior'*|*'Add a feature'*) ;;
  *) exit 83 ;;
esac
test "$(cat "$CODEX_HOME/auth.json")" = fixture-login
echo temporary-update > "$CODEX_HOME/auth.json"
if (touch checkout-write) 2>/dev/null; then exit 81; fi
if (touch .git/model-write) 2>/dev/null; then exit 82; fi
touch "$TMPDIR/model-write"
cat '%s'
`, checkout, root, home, home, root, root, networkProbe, checkout, promptTest))
	writeScript("gh", fmt.Sprintf(`
trace='%s'
case "$1 $2" in
  'issue view')
    echo "view $3" >> "$trace"
    case "$3" in
      7) echo '{"id":"obs7","title":"Observation","body":"Add a feature","state":"OPEN","labels":[{"name":"observation"}]}' ;;
      8) echo '{"id":"parent8","state":"OPEN"}' ;;
      9) echo '{"id":"closed9","state":"CLOSED"}' ;;
      *) exit 90 ;;
    esac ;;
  'issue create')
    test "$#" = 5
    test "$3" = --repo=owner/repo
    test "$5" = --body-file=-
    echo "create $4" >> "$trace"
    case "$4" in
      '--title=[core] Add behavior')
        cat >> "$trace"
        echo 'https://github.com/owner/repo/issues/101' ;;
      '--title=[cli] Expose behavior')
        cat >> "$trace"
        echo 'https://github.com/owner/repo/issues/102' ;;
      *) exit 91 ;;
    esac ;;
  'api graphql')
    test "$6" = parent=parent8
    echo "link $8" >> "$trace"
    number=${8##*/}
    if [ -f '%s' ] && [ "$number" = 102 ]; then exit 92; fi
    printf '{"data":{"addSubIssue":{"issue":{"id":"parent8"},"subIssue":{"number":%%s}}}}\n' "$number" ;;
  'issue comment')
    test "$3" = 7
    echo "comment $3" >> "$trace"
    cat >> "$trace" ;;
  *) exit 93 ;;
esac
`, trace, filepath.Join(root, "fail-link")))
	encodedPlan := `{"slices":[
	  {"title":"[cli] Expose behavior","goal":"Expose core behavior in the CLI","touched_paths":["app/main.go"],
	   "in_scope":["Add command"],"out_of_scope":["Other commands"],"done_when":["Command runs"],
	   "not_done_if":["Command exits early"],"required_verification":["go test ./app"],"depends_on":["core"],
	   "before_merge_checks":[{"check":"Confirm staging output","owner":"Release Engineer","timing":"Before merge"}]},
	  {"key":"core","title":"[core] Add behavior","goal":"Implement core behavior","touched_paths":["app/main.go"],
	   "in_scope":["Implement behavior"],"out_of_scope":["Other behavior"],"done_when":["New behavior works"],
	   "not_done_if":["Old behavior regresses"],"required_verification":["go test ./app"],"depends_on":[]}
	]}`
	writePlan := func(plan string) {
		t.Helper()
		message, err := json.Marshal(plan)
		require.NoError(t, err)
		raw := fmt.Appendf(nil, "{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":%s}}\n{\"type\":\"turn.completed\"}\n", message)
		require.NoError(t, os.WriteFile(promptTest, raw, 0600))
	}
	writePlan(encodedPlan)
	load := fixtureLoader(home, runtimeenv.FileKey+"="+filepath.Join(root, "owner-env"), "PATH="+bin+":/usr/bin:/bin",
		"GH_CONFIG_DIR="+filepath.Join(root, "github"), "PGPASSFILE="+filepath.Join(root, "pgpass"),
		"GH_TOKEN=fixture-token", "PGPASSWORD=fixture-password",
		"SUSHISOUP_DATABASE_URL=invalid-explicit-model-must-take-precedence")
	base := []string{"slice", "--repo", "owner/repo", "--config", config, "--engine", "codex", "--model", "fixture", "--effort", "low"}
	invoke := func(args ...string) (int, string, string) {
		var out, stderr bytes.Buffer
		code := runWithEnvironment(append(slices.Clone(base), args...), load, &out, &stderr)
		require.Empty(t, git("status", "--porcelain", "--untracked-files=all"))
		require.NoFileExists(t, filepath.Join(checkout, ".git", "model-write"))
		login, err := os.ReadFile(filepath.Join(home, ".codex", "auth.json"))
		require.NoError(t, err)
		require.Equal(t, "fixture-login", string(login))
		return code, out.String(), stderr.String()
	}
	readTrace := func() string {
		t.Helper()
		raw, err := os.ReadFile(trace)
		require.NoError(t, err)
		return string(raw)
	}
	t.Run("dry run", func(t *testing.T) {
		code, out, stderr := invoke("--goal", "Add behavior", "--dry-run")
		require.Zero(t, code, stderr)
		require.Less(t, strings.Index(out, "# [core]"), strings.Index(out, "# [cli]"))
		require.Contains(t, out, "## Dependencies\n\n- [core] Add behavior")
		require.Contains(t, out, "## Before Merge Checks")
		require.NoFileExists(t, trace)
	})
	t.Run("invalid plan fails before publication", func(t *testing.T) {
		writePlan(strings.Replace(encodedPlan, `"depends_on":["core"]`, `"depends_on":[]`, 1))
		t.Cleanup(func() { writePlan(encodedPlan) })
		code, out, stderr := invoke("--goal", "Add behavior", "--create")
		require.Equal(t, 1, code)
		require.Empty(t, out)
		require.Contains(t, stderr, "overlapping touched_paths")
		require.NoFileExists(t, trace)
	})
	t.Run("closed issues fail before planning", func(t *testing.T) {
		require.NoError(t, os.Remove(promptTest))
		t.Cleanup(func() { writePlan(encodedPlan); require.NoError(t, os.Remove(trace)) })
		code, out, stderr := invoke("--from-issue", "9", "--parent", "8", "--create")
		require.Equal(t, 1, code)
		require.Empty(t, out)
		require.Contains(t, stderr, "issue #9 must be OPEN")
		code, out, stderr = invoke("--from-issue", "7", "--parent", "9", "--create")
		require.Equal(t, 1, code)
		require.Empty(t, out)
		require.Contains(t, stderr, "issue #9 must be OPEN")
		require.Equal(t, "view 9\nview 7\nview 9\n", readTrace())
	})
	t.Run("create and link", func(t *testing.T) {
		t.Cleanup(func() { require.NoError(t, os.Remove(trace)) })
		code, out, stderr := invoke("--from-issue", "7", "--parent", "8", "--create", "--json")
		require.Zero(t, code, stderr)
		var result struct {
			Slices []struct {
				Title     string `json:"title"`
				DependsOn []int  `json:"depends_on"`
			} `json:"slices"`
			Created []struct{ Number int } `json:"created_issues"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &result))
		require.Len(t, result.Slices, 2)
		require.Equal(t, "[core] Add behavior", result.Slices[0].Title)
		require.Equal(t, []int{0}, result.Slices[1].DependsOn)
		require.Len(t, result.Created, 2)
		require.Equal(t, 101, result.Created[0].Number)
		require.Equal(t, 102, result.Created[1].Number)
		calls := readTrace()
		require.Regexp(t, `(?s)^view 7\nview 8\ncreate .*\[core\].*link child=.*/101\ncreate .*\[cli\].*## Dependencies\n\n- #101\n.*link child=.*/102\ncomment 7\n.*#101, #102\.$`, calls)
		require.Equal(t, 1, strings.Count(calls, "comment 7"))
		require.NotContains(t, calls, "status:")
		require.NotContains(t, calls, "attention:")
	})
	t.Run("link failure reports created numbers", func(t *testing.T) {
		require.NoError(t, os.WriteFile(filepath.Join(root, "fail-link"), nil, 0600))
		code, out, stderr := invoke("--from-issue", "7", "--parent", "8", "--create")
		require.Equal(t, 1, code)
		require.Empty(t, out)
		require.Contains(t, stderr, "link #102 under parent #8")
		require.Contains(t, stderr, "Confirmed created issues: #101, #102")
		calls := readTrace()
		require.Equal(t, 2, strings.Count(calls, "create --title"))
		require.NotContains(t, calls, "comment 7")
	})
}

func requireSliceSandbox(t *testing.T) {
	t.Helper()
	var argv []string
	switch runtime.GOOS {
	case "darwin":
		argv = []string{"/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true"}
	case "linux":
		argv = []string{"/usr/bin/unshare", "--user", "--map-current-user", "--mount", "--propagation", "private", "--",
			"/usr/bin/bwrap", "--unshare-user", "--disable-userns", "--unshare-pid", "--die-with-parent",
			"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--chdir", "/", "--", "/bin/true"}
	default:
		t.Skip("requires the Linux or macOS review sandbox")
	}
	if output, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
		t.Skipf("review sandbox unavailable: %v: %s", err, output)
	}
}
