package monitor

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func launchdFailures(ctx context.Context, environment []string) []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	var failed []string
	for _, job := range []string{"launcher", "pr-watcher", "review-service", "pm-step-service", "issue-label-projector", "escape-observer", "workflow-monitor"} {
		label := "local.sushisoup." + job
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		out, err := runtimeenv.Command(probe, environment, "/bin/launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), label)).Output()
		cancel()
		// Some jobs are opt-in. Never emit raw launchctl output: it may contain secrets.
		if err == nil && launchdConfigFailure(string(out)) {
			failed = append(failed, label)
		}
	}
	return failed
}

func launchdConfigFailure(output string) bool {
	var running, hasPID, configFailure bool
	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		switch key {
		case "state":
			running = value == "running"
		case "pid":
			hasPID = value != "" && value != "0"
		case "last exit code":
			code, _, _ := strings.Cut(value, ":")
			configFailure = code == "78"
		}
	}
	return configFailure && !running && !hasPID
}
