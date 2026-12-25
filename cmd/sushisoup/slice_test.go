//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestSliceCLI(t *testing.T) {
	if runtime.GOOS == "linux" && len(reviewprocess.MissingLinuxSandboxTools()) > 0 {
		t.Skip("Linux OS sandbox tools are unavailable")
	}
	// The bubblewrap runner intentionally does not restore executable paths
	// from the masked host /tmp, so install the fakes beside the test source.
	parent, err := filepath.Abs("../../tmp")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(parent, 0700))
	dir, err := os.MkdirTemp(parent, ".slice-cli-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	checkout, home, bin := filepath.Join(dir, "base"), filepath.Join(dir, "home"), filepath.Join(dir, "bin")
	for _, path := range []string{checkout, home, bin} {
		require.NoError(t, os.Mkdir(path, 0700))
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", checkout}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return string(out)
	}
	git("init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "summary.go"), []byte("package base\n\nfunc summarySourceFixture() {}\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("unrelatedSourceFixture"), 0600))
	require.NoError(t, os.Symlink(filepath.Join(dir, "outside.txt"), filepath.Join(checkout, "outside-link")))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "summary_test.go"), []byte("package base\n\nfunc summaryTestFixture() {}\n"), 0600))
	git("add", "summary.go", "summary_test.go", "outside-link")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "initial")
	write := func(path, text string, mode os.FileMode) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(text), mode))
	}
	hook, calls := filepath.Join(dir, "fsmonitor"), filepath.Join(dir, "calls")
	write(hook, "#!/bin/sh\nprintf called > "+strconv.Quote(hook+".called")+"\n", 0700)
	configDir := filepath.Join(home, ".config/sushisoup")
	require.NoError(t, os.MkdirAll(configDir, 0700))
	configPath := filepath.Join(configDir, "repositories.yml")
	write(configPath, fmt.Sprintf("repositories:\n- full_name: owner/repo\n  workspace_root: %s\n  default_branch: base\n", dir), 0600)
	envFile := filepath.Join(configDir, "env")
	write(envFile, "SUSHISOUP_DATABASE_URL=postgres://fixture-secret\n", 0600)
	require.NoError(t, os.Mkdir(filepath.Join(home, ".codex"), 0700))
	write(filepath.Join(home, ".codex/auth.json"), "fake-login", 0600)
	write(filepath.Join(bin, "multicall"), fmt.Sprintf(`#!/bin/sh
set -eu
[ "${0##*/}" = codex ]
# Feature keys from the Codex rust-v0.175.0 registry.
for arg do
  case "$arg" in
    features.shell_tool=*|features.view_image=*|features.apps=*|features.plugins=*|features.multi_agent=*|features.browser_use=*|features.in_app_browser=*|features.image_generation=*) ;;
    features.*) exit 18 ;;
  esac
done
case " $* " in *'features.shell_tool=false'*'features.view_image=false'*'mcp_servers={}'*) ;; *) exit 10;; esac
[ -n "$CODEX_HOME" ] && [ "$CODEX_HOME" != "$HOME/.codex" ]
[ -r "$PWD/schema.json" ]
[ "$(cat "$CODEX_HOME/auth.json")" = fake-login ]
[ -z "${SUSHISOUP_DATABASE_URL:-}" ]
[ -z "$(cat %q 2>/dev/null || true)" ]
if (printf unexpected > %q) 2>/dev/null; then exit 11; fi
prompt=$(cat)
case "$prompt" in *summary.go*summarySourceFixture*) ;; *) exit 12;; esac
case "$prompt" in *summaryTestFixture*) ;; *) exit 17;; esac
case "$prompt" in *unrelatedSourceFixture*|*uncommittedSourceFixture*) exit 16;; esac
if printf '%%s' "$prompt" | grep -q 'invalid-plan-fixture'; then
  printf '%%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"slices\":[]}"}}' '{"type":"turn.completed"}'
  exit 0
fi
cat <<'OUTPUT'
{"type":"item.completed","item":{"type":"agent_message","text":"{\"slices\":[{\"title\":\"[cli] Expose summary\",\"goal\":\"Expose the summary through the CLI\",\"touched_paths\":[\"cmd.go\"],\"in_scope\":[\"Wire the CLI\"],\"out_of_scope\":[\"Deployment\"],\"done_when\":[\"The CLI prints the summary\"],\"not_done_if\":[\"The CLI prints an empty summary\"],\"required_verification\":[\"go test ./...\"],\"depends_on\":[1]},{\"title\":\"[core] Compute summary\",\"goal\":\"Compute the summary in summary.go\",\"touched_paths\":[\"summary.go\"],\"in_scope\":[\"Summary logic\"],\"out_of_scope\":[\"CLI\"],\"done_when\":[\"The summary includes all entries\"],\"not_done_if\":[\"An entry is skipped\"],\"required_verification\":[\"go test ./...\"],\"depends_on\":[]}]}"}}
{"type":"turn.completed"}
OUTPUT
`, envFile, filepath.Join(checkout, "unexpected")), 0700)
	require.NoError(t, os.Symlink("multicall", filepath.Join(bin, "codex")))
	write(filepath.Join(bin, "gh"), fmt.Sprintf(`#!/bin/sh
set -eu
log=%q
case "$1 $2 ${3:-}" in
  'issue view 5')
    printf 'view 5\n' >> "$log"
    printf '%%s\n' '{"title":"Observation","body":"Review the summary feature","state":"OPEN","labels":[{"name":"observation"}]}' ;;
  'issue view 9'|'issue view 101'|'issue view 102')
    printf 'view %%s\n' "$3" >> "$log"
    printf '{"state":"OPEN","id":"node%%s"}\n' "$3" ;;
  'issue view 7')
    printf 'view 7\n' >> "$log"
    printf '%%s\n' '{"state":"CLOSED"}' ;;
  'issue create --repo=owner/repo')
    [ "$#" -eq 5 ]
    case "$4" in
      '--title=[core] Compute summary') number=101 ;;
      '--title=[cli] Expose summary')
        case "$5" in *'## Dependencies'*'#101'*) ;; *) exit 13;; esac
        number=102 ;;
      *) exit 14 ;;
    esac
    printf 'create %%s\n' "$number" >> "$log"
    printf 'https://github.com/owner/repo/issues/%%s\n' "$number" ;;
  'api graphql -f')
    [ "$5" = '-f' ] && [ "$6" = 'parent=node9' ] && [ "$7" = '-f' ]
    printf 'link %%s\n' "$8" >> "$log"
    printf '{"data":{"addSubIssue":{"subIssue":{"id":"%%s"}}}}\n' "${8#child=}" ;;
  'issue comment 5')
    [ "$7" = 'Drafted implementation slices: #101, #102.' ]
    printf 'comment 5\n' >> "$log" ;;
  *) exit 15 ;;
esac
`, calls), 0700)
	sakanaStarted := filepath.Join(dir, "sakana-started")
	write(filepath.Join(bin, "sakana"), "#!/bin/sh\ntouch "+strconv.Quote(sakanaStarted)+"\n", 0700)
	load := fixtureLoader(home, runtimeenv.FileKey+"="+envFile, "PATH="+bin+":"+os.Getenv("PATH"))
	base := []string{"slice", "--repo", "owner/repo", "--engine", "codex", "--model", "fixture", "--effort", "low"}
	invoke := func(args ...string) (int, string, string) {
		var out, diagnostics bytes.Buffer
		code := runWithEnvironment(append(append([]string(nil), base...), args...), load, &out, &diagnostics)
		return code, out.String(), diagnostics.String()
	}

	caller := filepath.Join(dir, "caller")
	require.NoError(t, os.MkdirAll(filepath.Join(caller, "app/config"), 0700))
	write(filepath.Join(caller, "app/config/repositories.yml"), "repositories: []\n", 0600)
	t.Chdir(caller)

	git("config", "core.fsmonitor", hook)
	committedSource, err := os.ReadFile(filepath.Join(checkout, "summary.go"))
	require.NoError(t, err)
	write(filepath.Join(checkout, "summary.go"), string(committedSource)+"// uncommittedSourceFixture\n", 0600)
	code, out, diag := invoke("--goal", "Show a summary", "--dry-run")
	require.NoFileExists(t, hook+".called")
	git("config", "--unset", "core.fsmonitor")
	require.Zero(t, code, diag)
	require.Contains(t, out, "## Required verification")
	require.Less(t, strings.Index(out, "# [core]"), strings.Index(out, "# [cli]"))
	require.NoFileExists(t, calls)
	require.Equal(t, " M summary.go\n", git("status", "--porcelain", "--untracked-files=all"))
	write(filepath.Join(checkout, "summary.go"), string(committedSource), 0600)
	require.Empty(t, git("status", "--porcelain", "--untracked-files=all"))

	code, out, diag = invoke("--create", "--goal", "invalid-plan-fixture summary")
	require.Equal(t, 1, code, diag)
	require.Empty(t, out)
	require.Contains(t, diag, "expected 1–3 slices")
	require.NoFileExists(t, calls)

	code, out, diag = invoke("--engine", "sakana", "--goal", "Show a summary", "--create")
	require.Equal(t, 1, code, diag)
	require.Empty(t, out)
	require.Contains(t, diag, "cannot isolate Sakana file reads")
	require.NoFileExists(t, sakanaStarted)
	require.NoFileExists(t, calls)

	code, out, diag = invoke("--create", "--from-issue", "7", "--parent", "9")
	require.Equal(t, 1, code, diag)
	require.Empty(t, out)
	require.Contains(t, diag, "#7 must be open")
	history, err := os.ReadFile(calls)
	require.NoError(t, err)
	require.Equal(t, "view 7\n", string(history))

	code, out, diag = invoke("--create", "--from-issue", "5", "--parent", "9", "--json")
	require.Zero(t, code, diag)
	var summary struct {
		IssueNumbers []int `json:"issue_numbers"`
		Slices       []struct {
			DependsOn []int `json:"depends_on"`
		} `json:"slices"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &summary))
	require.Equal(t, []int{101, 102}, summary.IssueNumbers)
	require.Len(t, summary.Slices, 2)
	require.Empty(t, summary.Slices[0].DependsOn)
	require.Equal(t, []int{0}, summary.Slices[1].DependsOn)
	history, err = os.ReadFile(calls)
	require.NoError(t, err)
	require.Equal(t, "view 7\nview 5\nview 9\ncreate 101\nview 101\nlink child=node101\ncreate 102\nview 102\nlink child=node102\ncomment 5\n", string(history))
	require.Empty(t, git("status", "--porcelain", "--untracked-files=all"))
}
