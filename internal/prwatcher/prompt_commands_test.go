package prwatcher

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/agentrun"
	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/pyshlex"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

// Pass paste-ready shell text through a temporary executable to recover exact
// argv. No rendered command ever invokes a real owner, Git, or DB writer.
func renderedArgv(t *testing.T, build func(string) string) []string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "pm's bin", "sushisoup")
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0700))
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\0' \"$@\"\n"), 0700))
	command := build(binary)
	require.True(t, strings.HasPrefix(command, pyshlex.Quote(binary)+" "), command)
	out, e := exec.Command("/bin/sh", "-c", command).Output()
	require.NoError(t, e)
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// Each command, with placeholders filled, reaches the owning Part 6/7/8
// argument parser. Owner commands stop at an injected Open hook; base-sync
// stops at path validation on a deliberately nonexistent worktree.
func TestRenderedCommandParsers(t *testing.T) {
	run, r, _, ciKeys := promptFixture()
	for _, kind := range []string{"classification", "rearm", "diagnose", "integrate", "abort", "push"} {
		t.Run(kind, func(t *testing.T) {
			missing := filepath.Join(t.TempDir(), "absent worktree")
			args := renderedArgv(t, func(binary string) string {
				switch kind {
				case "classification":
					return strings.NewReplacer("<valid_must_fix|retryable_external|needs_user_judgment|obsolete>", "valid_must_fix", "<factual-summary>", "'repository defect'", "<durable-ref>", "test:unit", "[--user-action <exact-action>]", "--user-action 'repair access'").Replace(recordCIClassificationCommand(binary, fixtureAs[store.WatcherRun](run), ciKeys[0]))
				case "rearm":
					return markPROpenCommand(binary, fixtureAs[store.WatcherRun](run), r)
				default:
					return strings.ReplaceAll(baseSyncCommand(binary, missing, kind, "", "feat/12", "main", fixtureAs[store.WatcherRun](run).RunID), BaseBranchPlaceholder, "release/next")
				}
			})
			var out, stderr bytes.Buffer
			if kind == "classification" || kind == "rearm" {
				opened := false
				code := agentrun.Run(args[0], args[1:], "", agentrun.Dependencies{Open: func(bool) (agentrun.Store, error) { opened = true; return nil, errors.New("parser reached open hook") }}, &out, &stderr)
				require.Equal(t, 1, code, stderr.String())
				require.True(t, opened, stderr.String())
			} else {
				require.Equal(t, "base-sync", args[0])
				home := t.TempDir()
				load := func() (runtimeenv.Environment, error) {
					return runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), runtimeenv.FileKey + "="}, runtimeenv.AccountHome)
				}
				code := basesync.Command(args[1:], load, &out, &stderr, func(_ runtimeenv.Environment, id string) (basesync.RunIdentity, error) {
					require.Equal(t, fixtureAs[store.WatcherRun](run).RunID, id)
					return basesync.RunIdentity{Repo: "o/r", Branch: "feat/12", Issue: 12}, nil
				})
				require.Equal(t, 1, code, stderr.String())
				require.Contains(t, stderr.String(), "ERROR:")
				require.NotContains(t, stderr.String(), "usage:")
			}
		})
	}
}
