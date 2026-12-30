package projector

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
)

type Store interface {
	List(context.Context, []string, *int, int) ([]store.Run, error)
	ProjectionRuns(context.Context, store.Run) ([]store.Run, error)
	Lock(context.Context, store.Run) error
	Unlock(context.Context, store.Run) error
	Reconciled(context.Context, store.Run) error
	Attempted(context.Context, store.Run) error
	Close()
}

type GitHub interface{ Run([]string) gh.Result }

var lifecycle = []string{"status:ready", "status:in-progress", "status:pr-open", "status:ready-to-merge", "status:blocked"}
var attention = []string{"attention:ci-failed", "attention:conflict", "attention:review"}
var targets = map[string]string{"ready": "status:ready", "claimed": "status:in-progress", "pm_started": "status:in-progress", "engineering": "status:in-progress", "reviewing": "status:in-progress", "fixing": "status:in-progress", "pr_open": "status:pr-open", "pr_watching": "status:pr-open", "ready_to_merge": "status:ready-to-merge", "blocked": "status:blocked", "done": "", "cancelled": ""}

func terminal(r store.Run) bool { return r.Status == "done" || r.Status == "cancelled" }
func due(r store.Run, now time.Time) bool {
	p, ok := r.Metadata[store.ProjectionKey].(map[string]any)
	if !ok {
		return true
	}
	if p["last_reconciled_status"] != r.Status || !reflect.DeepEqual(p["last_reconciled_generation"], r.Metadata["orchestration_generation"]) || !reflect.DeepEqual(p["last_reconciled_attention"], p["attention"]) {
		return true
	}
	s, _ := p["last_reconciled_at"].(string)
	t, e := time.Parse(time.RFC3339Nano, s)
	return e != nil || now.Sub(t) >= 30*time.Minute
}
func reconcile(r store.Run, siblings []store.Run, w io.Writer, run func([]string) gh.Result) bool {
	if !r.HasWritableIssue() {
		return true
	}
	pendingAttention := r.ProjectionMode == store.ProjectionPendingAttention
	p, _ := r.Metadata[store.ProjectionKey].(map[string]any)
	before, _ := p["last_reconciled_attention"].(map[string]any)
	after, _ := p["attention"].(map[string]any)
	target := ""
	order := []string{"status:blocked", "status:ready", "status:in-progress", "status:pr-open", "status:ready-to-merge", ""}
	rank := len(order) - 1
	merged, unfinished := false, false
	requested := map[string]bool{}
	unknown := map[string]bool{}
	for _, sibling := range siblings {
		// For attention already pending at the cancellation, keep the
		// cancelled run's previous contribution to the affected labels.
		if pendingAttention && sibling.ProjectionMode == store.ProjectionCancelled {
			sibling.Status = "blocked"
		}
		merged = merged || sibling.Status == "done"
		if terminal(sibling) {
			continue
		}
		unfinished = true
		level := slices.Index(order, targets[sibling.Status])
		if level >= 0 && level < rank {
			rank, target = level, targets[sibling.Status]
		}
		if sibling.PR == nil {
			continue
		}
		p, _ := sibling.Metadata[store.ProjectionKey].(map[string]any)
		a, _ := p["attention"].(map[string]any)
		watch := slices.Contains([]string{"pr_open", "pr_watching", "ready_to_merge", "fixing", "blocked"}, sibling.Status)
		for _, label := range attention {
			needed, known := a[label].(bool)
			requested[label] = requested[label] || watch && needed
			unknown[label] = unknown[label] || !watch || !known
		}
	}
	shouldClose := !pendingAttention && merged && !unfinished

	args := []string{"issue", "view", strconv.Itoa(r.Issue), "--repo", r.Repo, "--json", "labels"}
	if shouldClose {
		args[len(args)-1] = "labels,state"
	}
	result := run(args)
	warn := func(message, detail string) bool {
		fmt.Fprintf(w, "WARN: issue-label reconciliation %s %s#%d%s\n", message, r.Repo, r.Issue, detail)
		return false
	}
	if result.Code != 0 {
		return warn("could not read", ": "+strings.TrimSpace(result.Err))
	}
	var data map[string]any
	if json.Unmarshal([]byte(result.Out), &data) != nil {
		return warn("got malformed JSON for", "")
	}
	items, ok := data["labels"].([]any)
	if !ok {
		return warn("got an invalid label payload for", "")
	}
	current := map[string]bool{}
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			if v := m["name"]; v != nil && v != "" && v != false && v != float64(0) {
				current[fmt.Sprint(v)] = true
			}
		}
	}
	desired := map[string]bool{}
	for k, v := range current {
		desired[k] = v
	}
	if !pendingAttention {
		for _, label := range lifecycle {
			delete(desired, label)
		}
		if target != "" {
			desired[target] = true
		}
	}
	for _, label := range attention {
		if pendingAttention && reflect.DeepEqual(before[label], after[label]) {
			continue
		}
		if requested[label] {
			desired[label] = true
		} else if len(siblings) > 1 || !unknown[label] {
			delete(desired, label)
		}
	}
	if shouldClose {
		switch data["state"] {
		case "CLOSED":
		case "OPEN":
			result = run([]string{"issue", "close", strconv.Itoa(r.Issue), "--repo", r.Repo})
			if result.Code != 0 {
				return warn("could not close", ": "+strings.TrimSpace(result.Err))
			}
		default:
			return warn("got an invalid issue state for", "")
		}
	}
	var add, remove []string
	for _, l := range append(slices.Clone(lifecycle), attention...) {
		if desired[l] && !current[l] {
			add = append(add, l)
		}
		if current[l] && !desired[l] {
			remove = append(remove, l)
		}
	}
	sort.Strings(add)
	sort.Strings(remove)
	if len(add)+len(remove) == 0 {
		return true
	}
	args = []string{"issue", "edit", strconv.Itoa(r.Issue), "--repo", r.Repo}
	for _, l := range add {
		args = append(args, "--add-label", l)
	}
	for _, l := range remove {
		args = append(args, "--remove-label", l)
	}
	result = run(args)
	if result.Code != 0 {
		return warn("failed for", ": "+strings.TrimSpace(result.Err)+"\n      The projector will retry from the committed DB status.")
	}
	return true
}
func Once(ctx context.Context, s Store, id store.Identity, GH GitHub, now func() time.Time, repos []string, issue *int, limit int, w io.Writer) (int, int, error) {
	runs, e := s.List(ctx, repos, issue, limit)
	if e != nil {
		return 0, 0, e
	}
	success, failed := 0, 0
	for _, candidate := range runs {
		current := candidate
		ok := false
		skipped := false
		e = func() (err error) {
			if err = s.Lock(ctx, candidate); err != nil {
				return
			}
			defer func() {
				if u := s.Unlock(ctx, candidate); err == nil {
					err = u
				}
			}()
			siblings, err := s.ProjectionRuns(ctx, candidate)
			if err != nil {
				return err
			}
			index := slices.IndexFunc(siblings, func(r store.Run) bool { return r.RunID == candidate.RunID })
			if index < 0 {
				skipped = true
				return nil
			}
			current = siblings[index]
			if current.ProjectionMode == store.ProjectionHeld || current.ProjectionMode == store.ProjectionCancelled || current.Runner != id.Runner || current.Machine != id.Machine || !slices.Contains(repos, current.Repo) {
				skipped = true
				return
			}
			p, _ := current.Metadata[store.ProjectionKey].(map[string]any)
			if terminal(current) && reflect.DeepEqual(p["terminal_cleanup"], map[string]any{"status": current.Status, "generation": current.Metadata["orchestration_generation"]}) {
				skipped = true
				return
			}
			if !terminal(current) && !due(current, now()) {
				skipped = true
				return
			}
			ok = reconcile(current, siblings, w, GH.Run)
			if ok {
				err = s.Reconciled(ctx, current)
			}
			return
		}()
		if skipped && e == nil {
			continue
		}
		if e == nil && ok {
			success++
			continue
		}
		failed++
		if e != nil {
			fmt.Fprintf(w, "WARN: issue-label projector failed for %s#%d: %T\n", candidate.Repo, candidate.Issue, e)
		}
		if e = s.Attempted(ctx, current); e != nil {
			fmt.Fprintf(w, "WARN: issue-label projector could not record retry for %s#%d: %T\n", candidate.Repo, candidate.Issue, e)
		}
	}
	return success, failed, nil
}
