package slicer

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	inventory, source, err := checkoutContext(ctx, checkout, env, goal)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(struct {
		Goal   string          `json:"goal"`
		Paths  []string        `json:"tracked_paths"`
		Source []sourceExcerpt `json:"source_excerpts"`
	}{goal, inventory, source})
	if err != nil {
		return nil, err
	}
	return new(reviewprocess.Runner).Plan(reviewprocess.PlanOptions{
		Checkout: checkout, Engine: policy.Engine, Model: policy.Model, Effort: policy.Effort,
		Prompt: fmt.Sprintf(prompt, o.limit, o.repo, raw), Schema: schema, Deadline: deadline,
		Environment: env, Cancelled: func() bool { return ctx.Err() != nil },
	})
}

type sourceExcerpt struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

var goalWord = regexp.MustCompile(`[a-z0-9]{3,}`)

func checkoutContext(ctx context.Context, checkout string, env runtimeenv.Environment, goal string) ([]string, []sourceExcerpt, error) {
	// Read committed blobs by object ID. This avoids working-tree symlinks,
	// untracked files, Git filters, FSMonitor hooks and inherited Git settings.
	environment := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0"}
	if binaryPath, ok := env.ChildLookup("PATH"); ok {
		environment = append(environment, "PATH="+binaryPath)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	git := func(args ...string) *exec.Cmd {
		prefix := []string{"--no-replace-objects", "-c", "protocol.allow=never", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
			"--git-dir=" + filepath.Join(checkout, ".git"), "--work-tree=" + checkout}
		cmd := runtimeenv.Command(ctx, environment, "git", append(prefix, args...)...)
		cmd.Dir = checkout
		return cmd
	}
	tree, err := git("ls-tree", "-rlz", "HEAD").Output()
	if err != nil {
		return nil, nil, fmt.Errorf("inventory configured checkout: %w", err)
	}
	type entry struct {
		name, object string
		score        int
	}
	var paths []string
	var blobs []entry
	terms := map[string]bool{}
	for _, word := range goalWord.FindAllString(strings.ToLower(goal), -1) {
		terms[word] = true
	}
	// Cap source input to preserve room for the inventory, issue and output
	// in the single model call. Prefer source and tests named by the goal.
	const sourceBudget = 96 << 10
	const excerptBytes = 8 << 10
	for _, row := range bytes.Split(bytes.TrimSuffix(tree, []byte{0}), []byte{0}) {
		meta, name, ok := strings.Cut(string(row), "\t")
		if !ok {
			continue
		}
		paths = append(paths, name)
		fields := strings.Fields(meta)
		if len(fields) != 4 || fields[0] != "100644" && fields[0] != "100755" {
			continue
		}
		size, err := strconv.Atoi(fields[3])
		if err != nil || size == 0 || size > 4*sourceBudget {
			continue
		}
		score := 0
		for _, word := range goalWord.FindAllString(strings.ToLower(name), -1) {
			if terms[word] {
				score += 2
			}
		}
		base := strings.ToLower(filepath.Base(name))
		switch {
		case strings.HasPrefix(base, ".env"), strings.HasSuffix(base, ".pem"), strings.HasSuffix(base, ".key"):
			continue
		case base == "readme.md", base == "agents.md":
			score++
		}
		if score == 0 {
			continue
		}
		blobs = append(blobs, entry{name, fields[2], score})
	}
	slices.SortStableFunc(blobs, func(a, b entry) int { return b.score - a.score })
	var excerpts []sourceExcerpt
	remaining := sourceBudget
	for _, blob := range blobs {
		if remaining == 0 {
			break
		}
		content, err := git("cat-file", "blob", blob.object).Output()
		if err != nil {
			return nil, nil, fmt.Errorf("read committed source for %q: %w", blob.name, err)
		}
		if !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
			continue
		}
		length := min(len(content), remaining, excerptBytes)
		for length < len(content) && !utf8.RuneStart(content[length]) {
			length--
		}
		excerpts = append(excerpts, sourceExcerpt{blob.name, string(content[:length])})
		remaining -= length
	}
	return paths, excerpts, nil
}
