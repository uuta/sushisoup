package pmservice

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The child records original argv before redirecting only the fixture push to
// its bare remote. Everything else uses real git against the fixture; no network is used.
type prCommandConfig struct {
	Git, Bare, Root, Mode, Future string
	Override                      []string
	Out, Stderr                   []byte
	Exit                          int
}

func TestPRCommandChild(t *testing.T) {
	if os.Getenv("SUSHISOUP_PR_COMMAND_CHILD") != "1" {
		return
	}
	raw, err := os.ReadFile(os.Getenv("SUSHISOUP_PR_COMMAND_CONFIG"))
	if err != nil {
		panic(err)
	}
	var c prCommandConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		panic(err)
	}
	i := slices.Index(os.Args, "--")
	program, args := os.Args[i+1], os.Args[i+2:]
	f, err := os.OpenFile(filepath.Join(c.Root, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	if err := json.NewEncoder(f).Encode(append([]string{program}, args...)); err != nil {
		panic(err)
	}
	f.Close()
	if slices.Equal(args, c.Override) {
		os.Stdout.Write(c.Out)
		os.Stderr.Write(c.Stderr)
		os.Exit(c.Exit)
	}
	if len(args) > 2 && args[2] == "push" {
		if c.Mode == "push-timeout" {
			time.Sleep(time.Hour)
		}
		if c.Mode == "push-bad-stderr" {
			os.Stderr.Write([]byte{255})
			os.Exit(0)
		}
		// Refuse any push other than the one guarded destination and explicit refspec.
		if len(args) != 6 || args[3] != "https://github.com/o/r.git" || args[4] != "--" || !strings.Contains(args[5], ":refs/heads/feat/") {
			os.Exit(98)
		}
		args = slices.Clone(args)
		args[3] = c.Bare
	}
	cmd := exec.Command(c.Git, args...)
	cmd.Env = os.Environ()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			os.Exit(e.ExitCode())
		}
		panic(err)
	}
	if c.Future != "" && slices.Equal(args[2:], []string{"rev-parse", "--verify", "HEAD"}) {
		cmd = exec.Command(c.Git, "-C", args[1], "update-ref", "refs/heads/feat/1", c.Future)
		if err := cmd.Run(); err != nil {
			panic(err)
		}
	}
	os.Exit(0)
}
func prGit(t *testing.T, git string, env []string, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(git, append([]string{"-C", dir}, args...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}
func prWriteConfig(t *testing.T, c prCommandConfig) {
	t.Helper()
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(c.Root, "command.json"), raw, 0600))
}
func prCalls(t *testing.T, root string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var calls [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var args []string
		require.NoError(t, json.Unmarshal([]byte(line), &args))
		calls = append(calls, args)
	}
	return calls
}
