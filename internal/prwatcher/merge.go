package prwatcher

import (
	"fmt"
	"io"
	"math/big"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

type MergeGitHub interface{ Run([]string) gh.Result }
type MergeObserver interface {
	ObserveMerge(*store.WatcherRun) (*store.MergeObservation, error)
	IssueStates(string, []int) (map[int]string, error)
}
type MergeClient struct {
	GitHub MergeGitHub
	Now    func() time.Time
}

// read mirrors merge_reconciliation._read; text decode is outside its JSON catch.
func (c *MergeClient) read(endpoint string, pages bool) (any, error) {
	args := []string{"api", "--method", "GET", endpoint}
	if pages {
		args = append(args, "--paginate", "--slurp")
	}
	r := c.GitHub.Run(args)
	if e := runnotify.DecodeGH(r); e != nil {
		return nil, e
	}
	if r.Code != 0 {
		return nil, runtimeError("GitHub merge observation failed (exit %d)", r.Code)
	}
	v, e := pyjson.DecodeWithOptions([]byte(r.Out), pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
	malformed := func() (any, error) { return nil, runtimeError("GitHub merge observation returned malformed JSON") }
	if e != nil {
		return malformed()
	}
	if !pages {
		return v, nil
	}
	list, ok := v.([]any)
	if !ok {
		return malformed()
	}
	out := []any{}
	for _, v := range list {
		page, ok := v.([]any)
		if !ok {
			return malformed()
		}
		out = append(out, page...)
	}
	return out, nil
}
func mergeGet(v any, key string) (any, error) {
	if !pyjson.Truthy(v) {
		return nil, nil
	}
	o, ok := v.(*pyjson.Object)
	if !ok {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassAttributeError, "object has no attribute 'get'")
	}
	return o.Get(key), nil
}

func (c *MergeClient) ObserveMerge(run *store.WatcherRun) (*store.MergeObservation, error) {
	repo := run.Repository
	var number *big.Int
	if run.PRNumber != nil {
		number = big.NewInt(int64(*run.PRNumber))
	}
	outcome := func(s string) (*store.MergeObservation, error) { return &store.MergeObservation{Outcome: s}, nil }
	if number == nil {
		// urlencode preserves insertion order; Go Values.Encode sorts keys.
		query := "state=all&head=" + url.QueryEscape(strings.Split(repo, "/")[0]+":"+run.Branch) + "&base=" + url.QueryEscape(run.ParentBranch) + "&per_page=100"
		v, e := c.read("repos/"+repo+"/pulls?"+query, true)
		if e != nil {
			return nil, e
		}
		candidates := v.([]any)
		if len(candidates) == 0 {
			return outcome("no_matching_pr")
		}
		if len(candidates) != 1 {
			return outcome("ambiguous_pr")
		}
		if o, ok := candidates[0].(*pyjson.Object); ok {
			number, _ = o.Get("number").(*big.Int)
		}
		if number == nil || number.Sign() <= 0 {
			return nil, runtimeError("GitHub PR candidate has no valid number")
		}
	}
	endpoint := "repos/" + repo + "/pulls/" + pyjson.Str(number)
	v, e := c.read(endpoint, false)
	if e != nil {
		return nil, e
	}
	pr, ok := v.(*pyjson.Object)
	if !ok {
		return nil, runtimeError("GitHub PR observation is not an object")
	}
	head, base := pr.Get("head"), pr.Get("base")
	if !pyjson.Truthy(head) {
		head = pyjson.O()
	}
	if !pyjson.Truthy(base) {
		base = pyjson.O()
	}
	h, hok := head.(*pyjson.Object)
	b, bok := base.(*pyjson.Object)
	if !hok || !bok {
		return nil, runtimeError("GitHub PR coordinates are malformed")
	}
	// Keep Python's short circuit order, including malformed nested .get values.
	// The PR's actual base is authoritative: an owner may retarget a PR away
	// from the run's parent_branch, so the base ref is not a coordinate.
	mismatch := !pyjson.Equal(pr.Get("number"), number) || !pyjson.Equal(pr.Get("url"), "https://api.github.com/"+endpoint) || !pyjson.Equal(h.Get("ref"), run.Branch)
	if !mismatch {
		name, e := mergeGet(h.Get("repo"), "full_name")
		if e != nil {
			return nil, e
		}
		mismatch = !pyjson.Equal(name, repo)
	}
	if !mismatch {
		name, e := mergeGet(b.Get("repo"), "full_name")
		if e != nil {
			return nil, e
		}
		mismatch = !pyjson.Equal(name, repo)
	}
	if mismatch {
		return outcome("pr_coordinates_mismatch")
	}
	merged, isBool := pr.Get("merged").(bool)
	if !isBool || !merged || !pyjson.Equal(pr.Get("state"), "closed") || !pyjson.Truthy(pr.Get("merged_at")) {
		return &store.MergeObservation{Outcome: "not_merged", PRState: jsonString(pr.Get("state"))}, nil
	}
	sha := h.Get("sha")
	s, ok := sha.(string)
	if !ok && pyjson.Truthy(sha) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassTypeError, "expected string")
	}
	if len(s) != 40 || strings.Trim(s, "0123456789abcdef") != "" {
		return nil, runtimeError("merged PR has no valid head SHA")
	}
	events, e := c.read(fmt.Sprintf("repos/%s/issues/%s/timeline?per_page=100", repo, strconv.Itoa(run.Issue)), true)
	if e != nil {
		return nil, e
	}
	badTime := func() (*store.MergeObservation, error) {
		return nil, runtimeError("GitHub merge/timeline timestamps are malformed")
	}
	mergedAt, ok := parseTimestamp(pr.Get("merged_at"))
	raw, typed := pr.Get("merged_at").(string)
	// datetime.fromisoformat requires an aware merge timestamp, while naive
	// reopened timestamps fail only when compared with that aware value.
	aware := func(raw string) bool {
		_, n, ok := isoDate(raw)
		if !ok || len(raw) <= n {
			return false
		}
		tail := []rune(raw[n:])
		return strings.ContainsAny(string(tail[1:]), "Z+-")
	}
	if !ok || !typed || raw != pytext.Strip(raw) || !aware(raw) {
		return badTime()
	}
	for _, event := range events.([]any) {
		ev, ok := event.(*pyjson.Object)
		if !ok {
			return badTime()
		}
		if pyjson.Equal(ev.Get("event"), "reopened") {
			at, ok := parseTimestamp(ev.Get("created_at"))
			raw, typed := ev.Get("created_at").(string)
			if !ok || !typed || raw != pytext.Strip(raw) || !aware(raw) {
				return badTime()
			}
			if at.After(mergedAt) {
				return outcome("issue_reopened_after_merge")
			}
		}
	}
	linked := false
	for _, event := range events.([]any) {
		ev := event.(*pyjson.Object)
		if !pyjson.Equal(ev.Get("event"), "cross-referenced") {
			continue
		}
		var value any = ev.Get("source")
		for _, key := range []string{"issue", "pull_request", "url"} {
			value, e = mergeGet(value, key)
			if e != nil {
				return nil, e
			}
		}
		if pyjson.Equal(value, pr.Get("url")) {
			linked = true
			break
		}
	}
	if !linked {
		return outcome("issue_link_unverified")
	}
	html, exists := pr.Lookup("html_url")
	if !exists {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassKeyError, "html_url")
	}
	now := c.Now
	if now == nil {
		now = time.Now
	}
	facts := &store.MergeObservation{Outcome: "merged", PRNumber: number, PRURL: jsonString(html),
		HeadSHA: s, HeadBranch: jsonString(h.Get("ref")), BaseBranch: text(b.Get("ref")), MergedAt: raw,
		ObservedAt: store.PythonTimestamp(now())}
	if run.HasWorkRecord {
		facts.MergeCommitSHA, _ = pr.Get("merge_commit_sha").(string)
		facts.MergedBy = jsonString(objectOrEmpty(pr.Get("merged_by")).Get("login"))
		if err := fillLandingFacts(facts, c.read, repo, os.Stderr); err != nil {
			return nil, err
		}
	}
	return facts, nil
}

// ReconcileMerges observes merges before considering closed blocked issues.
func ReconcileMerges(db Store, repos map[string]config.Repository, observer MergeObserver, notifier Notifier, stderr io.Writer) ([]*store.WatcherRun, error) {
	if stderr == nil {
		stderr = os.Stderr
	}
	rows, e := db.ListMergeReconciliationRuns()
	if e != nil {
		return nil, e
	}
	completed := []*store.WatcherRun{}
	eligible := map[string][]*store.WatcherRun{}
	for _, run := range rows {
		repo := run.Repository
		cfg, ok := repos[repo]
		if !ok || !cfg.Enabled {
			continue
		}
		label := repo + "#" + strconv.Itoa(run.Issue)
		evidence, e := observer.ObserveMerge(run)
		if e != nil {
			if !(runtimeFamily(e) || reviewprotocol.IsClass(e, reviewprotocol.ClassKeyError, reviewprotocol.ClassTypeError, reviewprotocol.ClassAttributeError)) {
				return nil, e
			}
			reason := "malformed GitHub observation"
			if runtimeFamily(e) {
				reason = e.Error()
			}
			fmt.Fprintf(stderr, "WARN: merge reconciliation %s: %s\n", label, reason)
			continue
		}
		outcome := evidence.Outcome
		if outcome == "" {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassKeyError, "outcome")
		}
		if outcome != "merged" {
			if run.Status == "blocked" && (outcome == "no_matching_pr" || (outcome == "not_merged" && valueOrZero(evidence.PRState) == "closed")) {
				eligible[repo] = append(eligible[repo], run)
			}
			fmt.Fprintf(stderr, "Merge reconciliation %s: %s\n", label, outcome)
			continue
		}
		pr, e := strconv.Atoi(evidence.PRNumber.String())
		if e != nil {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassOverflowError, e.Error())
		}
		row, e := db.CompleteObservedMerge(run, pr, evidence)
		if e != nil {
			return nil, e
		}
		if row == nil {
			fmt.Fprintf(stderr, "Merge reconciliation %s: run changed; reobserve next pass\n", label)
			continue
		}
		completed = append(completed, row)
		cleaned := false
		e = safeNotify(func() error { var err error; cleaned, err = notifier.Done(run); return err })
		if e != nil {
			fmt.Fprintf(stderr, "WARN: merged issue cleanup failed for %s: %s\n", label, watcherrors.Class(e))
		} else if !cleaned {
			fmt.Fprintf(stderr, "WARN: merged issue cleanup incomplete for %s\n", label)
		}
	}
	for repo, runs := range eligible {
		numbers := make([]int, 0, len(runs))
		for _, run := range runs {
			if !slices.Contains(numbers, run.Issue) {
				numbers = append(numbers, run.Issue)
			}
		}
		states, err := observer.IssueStates(repo, numbers)
		if err != nil {
			fmt.Fprintf(stderr, "WARN: blocked issue states %s: %s\n", repo, watcherrors.Class(err))
			continue
		}
		for _, run := range runs {
			number := run.Issue
			if states[number] != "CLOSED" {
				continue
			}
			row, err := db.CancelClosedIssue(run)
			if err != nil {
				return nil, err
			}
			if row != nil {
				completed = append(completed, row)
			}
		}
	}
	return completed, nil
}

// IssueStates batches aliased issues, discarding the repository's entire read
// when any chunk fails or is incomplete.
func (c *MergeClient) IssueStates(repo string, numbers []int) (map[int]string, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return nil, runtimeError("invalid repository")
	}
	states := map[int]string{}
	for start := 0; start < len(numbers); start += 100 {
		end := start + 100
		if end > len(numbers) {
			end = len(numbers)
		}
		var fields strings.Builder
		for _, n := range numbers[start:end] {
			if n <= 0 {
				return nil, runtimeError("invalid issue number")
			}
			fmt.Fprintf(&fields, "i%d:issue(number:%d){state} ", n, n)
		}
		query := fmt.Sprintf("query { repository(owner:%q,name:%q) { %s } }", parts[0], parts[1], fields.String())
		r := c.GitHub.Run([]string{"api", "graphql", "-f", "query=" + query})
		if err := runnotify.DecodeGH(r); err != nil {
			return nil, err
		}
		if r.Code != 0 {
			return nil, runtimeError("GitHub issue state read failed")
		}
		value, err := pyjson.Decode([]byte(r.Out))
		if err != nil {
			return nil, runtimeError("malformed issue states")
		}
		doc, ok := value.(*pyjson.Object)
		if !ok || pyjson.Truthy(doc.Get("errors")) {
			return nil, runtimeError("GitHub issue state read failed")
		}
		data, ok := doc.Get("data").(*pyjson.Object)
		if !ok {
			return nil, runtimeError("missing issue states")
		}
		repository, ok := data.Get("repository").(*pyjson.Object)
		if !ok {
			return nil, runtimeError("missing repository")
		}
		for _, n := range numbers[start:end] {
			issue, ok := repository.Get(fmt.Sprintf("i%d", n)).(*pyjson.Object)
			if !ok {
				return nil, runtimeError("missing issue")
			}
			state, _ := issue.Get("state").(string)
			if state != "OPEN" && state != "CLOSED" {
				return nil, runtimeError("invalid issue state")
			}
			states[n] = state
		}
	}
	return states, nil
}
