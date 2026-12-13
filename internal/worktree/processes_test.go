package worktree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProcessDirectoriesFields(t *testing.T) {
	dirs, err := parseProcessDirectories([]byte("p12\x00\nfcwd\x00n/work tree/line\nbreak\x00\np13\x00\nfcwd\x00n/outside\x00\n"))
	require.NoError(t, err)
	require.Equal(t, map[int]string{12: "/work tree/line\nbreak", 13: "/outside"}, dirs)
	for _, out := range []string{"p0\x00", "pno\x00", "n/tmp\x00", "p12\x00nrelative\x00"} {
		_, err := parseProcessDirectories([]byte(out))
		require.Error(t, err)
	}
}

func TestTerminationBoundariesAndFailures(t *testing.T) {
	for _, scenario := range []string{"stopped", "remaining", "scan_failure", "moved_outside"} {
		t.Run(scenario, func(t *testing.T) {
			scans := 0
			signals := map[int][]syscall.Signal{}
			stopped, remaining, err := terminateProcesses("/work/1", 0, 0, func() (map[int]processInfo, error) {
				scans++
				if scenario == "scan_failure" {
					return nil, errors.New("cannot enumerate")
				}
				dirs := map[int]processInfo{20: {Directory: "/work/10"}, 21: {Directory: "/outside"}}
				if scans == 1 || scenario == "remaining" {
					dirs[10] = processInfo{Directory: "/work/1"}
				}
				if scans <= 2 || scenario == "remaining" {
					dirs[11] = processInfo{Directory: "/work/1/nested"}
				}
				if scans > 1 && scenario == "moved_outside" {
					dirs[10] = processInfo{Directory: "/outside"}
					dirs[11] = processInfo{Directory: "/outside"}
				}
				return dirs, nil
			}, func(pid int, sig syscall.Signal) error {
				require.Contains(t, []int{10, 11}, pid)
				signals[pid] = append(signals[pid], sig)
				if scenario == "remaining" {
					return syscall.EPERM
				}
				return nil
			})
			switch scenario {
			case "stopped":
				require.NoError(t, err)
				require.Equal(t, 2, stopped)
				require.Zero(t, remaining)
				require.Equal(t, []syscall.Signal{syscall.SIGTERM}, signals[10])
				require.Equal(t, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}, signals[11])
			case "remaining":
				require.ErrorContains(t, err, "operation not permitted")
				require.Zero(t, stopped)
				require.Equal(t, 2, remaining)
			case "scan_failure":
				require.ErrorContains(t, err, "cannot enumerate")
				require.Empty(t, signals)
			case "moved_outside":
				require.NoError(t, err)
				require.Zero(t, stopped)
				require.Zero(t, remaining)
				require.Equal(t, []syscall.Signal{syscall.SIGTERM}, signals[10])
				require.Equal(t, []syscall.Signal{syscall.SIGTERM}, signals[11])
			}
		})
	}
}

func TestNewlyDiscoveredProcessGetsOwnGrace(t *testing.T) {
	for _, childIgnoresTerm := range []bool{false, true} {
		t.Run(fmt.Sprint("ignore_term=", childIgnoresTerm), func(t *testing.T) {
			const grace = 300 * time.Millisecond
			termAt, killAt := map[int]time.Time{}, map[int]time.Time{}
			childSeen := false
			stopped, remaining, err := terminateProcesses("/work/1", grace, 0, func() (map[int]processInfo, error) {
				dirs := map[int]processInfo{30: {Directory: "/outside"}}
				if killAt[10].IsZero() {
					dirs[10] = processInfo{Directory: "/work/1"}
				}
				// The parent spawns a child during its SIGTERM handler.
				if !termAt[10].IsZero() {
					childSeen = true
				}
				childAlive := termAt[11].IsZero() || childIgnoresTerm
				if childSeen && childAlive && killAt[11].IsZero() {
					dirs[11] = processInfo{Directory: "/work/1/child"}
				}
				return dirs, nil
			}, func(pid int, sig syscall.Signal) error {
				require.Contains(t, []int{10, 11}, pid)
				switch sig {
				case syscall.SIGTERM:
					require.True(t, termAt[pid].IsZero(), "SIGTERM only once per discovered PID")
					termAt[pid] = time.Now()
				case syscall.SIGKILL:
					require.False(t, termAt[pid].IsZero(), "SIGTERM must precede SIGKILL")
					require.GreaterOrEqual(t, time.Since(termAt[pid]), grace, "each PID gets its own full grace interval")
					killAt[pid] = time.Now()
				default:
					t.Fatalf("unexpected signal %v", sig)
				}
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, 2, stopped)
			require.Zero(t, remaining)
			require.True(t, termAt[11].After(termAt[10]))
			require.True(t, termAt[11].Before(killAt[10]), "child discovered during parent grace")
			if childIgnoresTerm {
				require.True(t, killAt[11].After(killAt[10]))
			} else {
				require.True(t, killAt[11].IsZero())
			}
		})
	}
}

func TestProcessDirectoriesCommandWarnings(t *testing.T) {
	for _, scenario := range []string{"successful_warning", "command_failure", "malformed_output", "ps_failure", "ps_malformed"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			// This adapter test only reads synthetic PIDs; it never sends a signal.
			script := "#!/bin/sh\nprintf 'p123\\000\\nn/work tree/nested\\000\\n'\n"
			if scenario == "malformed_output" {
				script = "#!/bin/sh\nprintf 'pbad\\000\\n'\n"
			}
			script += "printf '%s\\n' \"lsof: WARNING: can't stat() overlay file system /var/lib/docker/rootfs/overlayfs/test\" \"      Output information may be incomplete.\" \"lsof: WARNING: can't stat() nsfs file system /run/docker/netns/test\" >&2\n"
			if scenario == "command_failure" {
				script += "exit 1\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "lsof"), []byte(script), 0755))
			psScript := "#!/bin/sh\nprintf '123 ?\\n'\n"
			if scenario == "ps_failure" {
				psScript += "exit 1\n"
			}
			if scenario == "ps_malformed" {
				psScript = "#!/bin/sh\nprintf '123\\n'\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "ps"), []byte(psScript), 0755))
			t.Setenv("PATH", dir)
			dirs, err := processDirectories()
			switch scenario {
			case "successful_warning":
				require.NoError(t, err)
				require.Equal(t, map[int]processInfo{123: {Directory: "/work tree/nested"}}, dirs)
			case "command_failure":
				require.ErrorContains(t, err, "exit status 1")
				require.ErrorContains(t, err, "can't stat() overlay")
				require.Nil(t, dirs)
			case "ps_failure":
				require.ErrorContains(t, err, "enumerate processes with ps")
				require.Nil(t, dirs)
			case "ps_malformed":
				require.ErrorContains(t, err, "invalid terminal data")
				require.Nil(t, dirs)
			case "malformed_output":
				require.ErrorContains(t, err, "invalid process ID")
				require.Nil(t, dirs)
			}
		})
	}
}

func TestProcessTerminalsFields(t *testing.T) {
	terminals, err := parseProcessTerminals([]byte(" 12 ?\n13 ??\n14 pts/0\n15 ttys004\n"))
	require.NoError(t, err)
	require.Equal(t, map[int]bool{12: false, 13: false, 14: true, 15: true}, terminals)
	for _, text := range []string{"", "pid tty", "0 ?", "12", "12 ? extra"} {
		_, err := parseProcessTerminals([]byte(text))
		require.Error(t, err)
	}
}

func TestTerminalPreflightProtectsWholeSelection(t *testing.T) {
	for _, ttyInside := range []bool{true, false} {
		t.Run(fmt.Sprint("tty_inside=", ttyInside), func(t *testing.T) {
			ttyDir := "/outside"
			if ttyInside {
				ttyDir = "/work/1/editor"
			}
			snapshot := map[int]processInfo{10: {Directory: "/work/1"}, 11: {Directory: ttyDir, HasTTY: true}}
			signals := []int{}
			stopped, remaining, err := terminateProcesses("/work/1", 0, 0, func() (map[int]processInfo, error) { return snapshot, nil }, func(pid int, _ syscall.Signal) error {
				require.Equal(t, 10, pid, "never signal a process with a controlling terminal")
				signals = append(signals, pid)
				delete(snapshot, pid)
				return nil
			})
			if ttyInside {
				require.ErrorContains(t, err, "controlling terminal")
				require.Empty(t, signals, "preflight must finish before signaling even the detached process")
				require.Zero(t, stopped)
				require.Equal(t, 2, remaining)
			} else {
				require.NoError(t, err)
				require.Equal(t, []int{10}, signals)
				require.Equal(t, 1, stopped)
				require.Zero(t, remaining)
			}
		})
	}
}
