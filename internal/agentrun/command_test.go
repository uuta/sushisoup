package agentrun

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArgumentBoundary(t *testing.T) {
	for _, name := range []string{"engineer-result", "mark-pr-open", "mark-blocked", "record-ci-failure-classification", "model-settings", "provision-labels"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
				t.Setenv(key, "")
			}
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			for _, args := range [][]string{{"--help"}, {"--unknown"}} {
				var out, errout bytes.Buffer
				d := Dependencies{Get: func(string) string { return "" }, Environment: []string{"HOME=" + dir, "PATH=" + dir}, Open: func(bool) (Store, error) { t.Fatal("arguments reached DB"); return nil, nil }}
				code := Run(name, args, dir, d, &out, &errout)
				want := 2
				if args[0] == "--help" {
					want = 0
				}
				if code != want {
					t.Errorf("%v: %d want %d; %s", args, code, want, errout.String())
				}
			}
		})
	}
}
func TestOptionValues(t *testing.T) {
	for _, test := range []struct {
		args  []string
		ok    bool
		value string
	}{{[]string{"--summary", "-x"}, false, ""}, {[]string{"--summary=-x"}, true, "-x"}, {[]string{"--summary", "-1x"}, true, "-1x"}, {[]string{"--summary", "-.5"}, true, "-.5"}, {[]string{"--summary", "-inf"}, false, ""}, {[]string{"--summary", "- x"}, true, "- x"}, {[]string{"--summary=a", "--summary", "b"}, true, "b"}} {
		o, e := parse(test.args, nil, []string{"summary"}, false)
		if (e == nil) != test.ok || e == nil && o.values["summary"] != test.value {
			t.Errorf("%v: %v %v", test.args, o, e)
		}
	}
}

func TestEveryTypedOptionOccurrence(t *testing.T) {
	for _, tc := range []struct {
		name, key, first, last string
	}{
		{"mark-blocked", "issue", "bad", "1"},
		{"mark-pr-open", "issue", "bad", "1"},
		{"mark-pr-open", "pr", "bad", "7"},
		{"engineer-result", "issue", "bad", "1"},
		{"record-ci-failure-classification", "issue", "bad", "1"},
		{"record-ci-failure-classification", "classification", "unknown", "valid_must_fix"},
	} {
		t.Run(tc.name+"/"+tc.key, func(t *testing.T) {
			dir := t.TempDir()
			for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
				t.Setenv(key, "")
			}
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			for _, equal := range []bool{false, true} {
				args := []string{"--" + tc.key, tc.first, "--" + tc.key, tc.last}
				if equal {
					args = []string{"--" + tc.key + "=" + tc.first, "--" + tc.key + "=" + tc.last}
				}
				// Include every required flag so a missing argument cannot mask the bug.
				base := []string{"--repo", "o/r", "--issue", "1"}
				switch tc.name {
				case "mark-blocked":
					base = append(base, "--reason", "blocker")
				case "mark-pr-open":
					base = append(base, "--pr", "7")
				case "engineer-result":
					base = append(base, "--step", "s", "--generation", "g", "--base-sha", "b", "--head-sha", "h", "--result-kind", "candidate", "--verification-evidence", "{}")
				case "record-ci-failure-classification":
					base = append(base, "--failure-key", "x", "--classification", "valid_must_fix", "--summary", "x", "--evidence-ref", "x")
				}
				var out, errout bytes.Buffer
				opened := false
				d := Dependencies{Get: func(string) string { return "" }, Environment: []string{"HOME=" + dir, "PATH=" + dir}, Open: func(bool) (Store, error) { opened = true; return nil, fmt.Errorf("unexpected DB access") }}
				code := Run(tc.name, append(base, args...), dir, d, &out, &errout)
				if code != 2 || opened || out.Len() != 0 || !strings.Contains(errout.String(), "usage:") {
					t.Fatalf("equals=%v: code=%d opened=%v stdout=%q stderr=%q", equal, code, opened, out.String(), errout.String())
				}
			}
		})
	}
	for _, tc := range []struct{ key, first, last string }{
		{"issue", "2", "1"}, {"pr", "8", "7"},
		{"result-kind", "blocked", "candidate"}, {"classification", "obsolete", "valid_must_fix"},
	} {
		o, err := parse([]string{"--" + tc.key, tc.first, "--" + tc.key + "=" + tc.last}, nil, []string{tc.key}, false)
		if err != nil || o.values[tc.key] != tc.last {
			t.Errorf("valid repetition %s: %v %v", tc.key, o, err)
		}
	}
}
func TestPanicExitCodes(t *testing.T) {
	for _, name := range []string{"engineer-result", "mark-pr-open", "record-ci-failure-classification", "mark-blocked", "model-settings", "provision-labels"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
				t.Setenv(key, "")
			}
			args := []string{"--repo", "o/r", "--issue", "1"}
			switch name {
			case "engineer-result":
				args = engineerArguments()
			case "mark-pr-open":
				args = append(args, "--pr", "2")
			case "mark-blocked":
				args = append(args, "--reason", "specific")
			case "record-ci-failure-classification":
				args = append(args, "--failure-key", "x", "--classification", "valid_must_fix", "--summary", "x", "--evidence-ref", "x")
			case "model-settings":
				args = []string{"show"}
			case "provision-labels":
				args = []string{}
				if e := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module github.com/uuta/sushisoup\n"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			d := Dependencies{Get: func(string) string { return "" }, Environment: []string{"HOME=" + dir, "PATH=" + dir}, Open: func(bool) (Store, error) { panic("canary must not escape") }, Home: func() (string, error) { panic("canary must not escape") }}
			var out, errout bytes.Buffer
			got := Run(name, args, dir, d, &out, &errout)
			want := 1
			if name == "engineer-result" {
				want = 2
			}
			if got != want || strings.Contains(errout.String(), "canary") || !strings.Contains(errout.String(), "RuntimeError") {
				t.Fatal(fmt.Sprintf("code %d want %d: %s", got, want, errout.String()))
			}
		})
	}
}

func TestRefValidationStopsBeforeFurtherGit(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "git")
	log := filepath.Join(dir, "calls")
	if e := os.WriteFile(program, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$OWNED_CALL_LOG\"\nexit 1\n"), 0700); e != nil {
		t.Fatal(e)
	}
	_, e := lockRefs(Dependencies{Git: program, Environment: []string{"HOME=" + dir, "PATH=" + dir, "OWNED_CALL_LOG=" + log}}, dir, "feat/1", strings.Repeat("a", 40))
	if class(e) != "EngineerReportRejected" || e.Error() != "could not verify the assigned branch and committed worktree HEAD" {
		t.Fatalf("%v", e)
	}
	raw, e := os.ReadFile(log)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Count(string(raw), "\n") != 1 || !strings.Contains(string(raw), "check-ref-format") {
		t.Fatalf("unexpected git calls %q", raw)
	}
}

// These fixtures exercise the update-ref protocol without invoking Git or a DB.
func TestRefLockWindowFailures(t *testing.T) {
	for _, mode := range []string{"ack", "missing-lock", "symbolic-changed", "launch", "release"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			program := filepath.Join(dir, "git")
			log := filepath.Join(dir, "calls")
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$OWNED_CALL_LOG"
if [ "$1" = '-C' ]; then shift 2; fi
case "$1" in
check-ref-format|diff) exit 0 ;;
symbolic-ref)
 if [ -e "$OWNED_ROOT/prepared" ] && [ "$OWNED_MODE" = symbolic-changed ]; then printf 'refs/heads/other\n'; else printf 'refs/heads/feat/1\n'; fi ;;
rev-parse)
 if [ "$2" = --git-path ]; then printf '%s/HEAD.lock\n' "$OWNED_ROOT"; else
  printf 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n'
  if [ "$OWNED_MODE" = launch ]; then /bin/rm "$0"; fi
 fi ;;
update-ref)
 while IFS= read -r line; do
  case "$line" in
  start) if [ "$OWNED_MODE" = ack ]; then printf 'wrong\n'; else printf 'start: ok\n'; fi ;;
  prepare) : > "$OWNED_ROOT/prepared"; if [ "$OWNED_MODE" != missing-lock ]; then : > "$OWNED_ROOT/HEAD.lock"; fi; printf 'prepare: ok\n' ;;
  abort) /bin/rm -f "$OWNED_ROOT/HEAD.lock"; printf 'abort: ok\n' ;;
  esac
 done ;;
esac
`
			if e := os.WriteFile(program, []byte(script), 0700); e != nil {
				t.Fatal(e)
			}
			release, e := lockRefs(Dependencies{Git: program, Environment: []string{"HOME=" + dir, "PATH=" + dir, "OWNED_ROOT=" + dir, "OWNED_MODE=" + mode, "OWNED_CALL_LOG=" + log}}, dir, "feat/1", strings.Repeat("a", 40))
			if mode == "release" {
				if e != nil {
					t.Fatal(e)
				}
				release()
				if _, err := os.Stat(filepath.Join(dir, "HEAD.lock")); !os.IsNotExist(err) {
					t.Fatal("lock survived teardown")
				}
				return
			}
			if e == nil {
				release()
				t.Fatal("fault was accepted")
			}
			want := "could not lock the assigned branch and worktree HEAD"
			if mode == "missing-lock" || mode == "symbolic-changed" {
				want = "worktree HEAD changed while acquiring the Git reference locks"
			}
			if mode == "launch" {
				if class(e) == "EngineerReportRejected" {
					t.Fatal("launch error would block")
				}
				return
			}
			if e.Error() != want {
				t.Fatalf("%v", e)
			}
			calls, _ := os.ReadFile(log)
			if mode == "missing-lock" && strings.Count(string(calls), "symbolic-ref") != 1 {
				t.Fatal("missing HEAD.lock did not short circuit")
			}
			if mode == "symbolic-changed" && strings.Count(string(calls), "diff --no-ext-diff --quiet HEAD --") != 1 {
				t.Fatal("changed symbolic ref did not short circuit")
			}
		})
	}
}

// Python resolves Path.cwd() before decoding submission evidence. A nil store
// makes any attempted replay or rejection block fail this test as well.
func TestEngineerDeletedCWDBeforeEvidence(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	cwd := filepath.Join(dir, "deleted")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	if err := os.Remove(cwd); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	args := engineerArguments()
	args[len(args)-1] = "{"
	code := Run("engineer-result", args, ".", Dependencies{}, &out, &errout)
	if code != 2 || out.Len() != 0 || !strings.HasPrefix(errout.String(), "ERROR: Engineer result NOT recorded: ") || strings.Contains(errout.String(), "verification evidence must be valid JSON") || strings.Contains(errout.String(), "EngineerReportRejected") || strings.Contains(errout.String(), "durably recorded") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errout.String())
	}
}
