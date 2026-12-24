package slicer

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

//go:embed schema.json
var schema []byte

//go:embed prompt.txt
var prompt string

func draftSlices(ctx context.Context, goal, checkout string, o options, env runtimeenv.Environment, policy store.ReviewModelPolicy) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, planningTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	inventory, err := trackedPaths(ctx, checkout, env)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(struct {
		Goal  string   `json:"goal"`
		Paths []string `json:"tracked_paths"`
	}{goal, inventory})
	if err != nil {
		return nil, err
	}
	return new(reviewprocess.Runner).Plan(reviewprocess.PlanOptions{
		Checkout: checkout, Engine: policy.Engine, Model: policy.Model, Effort: policy.Effort,
		Prompt: fmt.Sprintf(prompt, o.limit, o.repo, raw), Schema: schema, Deadline: deadline,
		Environment: env, Cancelled: func() bool { return ctx.Err() != nil },
	})
}

func trackedPaths(ctx context.Context, checkout string, env runtimeenv.Environment) ([]string, error) {
	// Pin the work tree and Git directory and disable FSMonitor before any
	// inspection. Avoid inherited Git settings, optional locks and hooks.
	environment := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0"}
	if binaryPath, ok := env.ChildLookup("PATH"); ok {
		environment = append(environment, "PATH="+binaryPath)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := runtimeenv.Command(ctx, environment, "git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
		"--git-dir="+filepath.Join(checkout, ".git"), "--work-tree="+checkout, "ls-files", "-z", "--cached")
	cmd.Dir = checkout
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inventory configured checkout: %w", err)
	}
	paths := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(out) == 0 {
		paths = nil
	}
	return paths, nil
}
