package prwatcher

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func flattenMergePages(v any) (any, error) {
	pages, ok := v.([]any)
	if !ok {
		return nil, runtimeError("malformed commit pull pages")
	}
	out := []any{}
	for _, page := range pages {
		items, ok := page.([]any)
		if !ok {
			return nil, runtimeError("malformed commit pull page")
		}
		out = append(out, items...)
	}
	return out, nil
}

// GitHub reports the final landed commit for all three methods. Walk only
// first parents and use explicit PR associations, never timestamps, as membership.
func fillLandingFacts(f *store.MergeObservation, read func(string, bool) (any, error), repo string, warnings io.Writer) error {
	validSHA := func(v any) bool {
		s, ok := v.(string)
		return ok && len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
	}
	if !validSHA(f.MergeCommitSHA) || !validSHA(f.HeadSHA) || text(f.BaseBranch) == "" {
		return runtimeError("missing or malformed merge coordinates")
	}
	if _, ok := parseTimestamp(f.MergedAt); !ok {
		return runtimeError("missing merge timestamp")
	}
	sha := text(f.MergeCommitSHA)
	landed := []string{}
	seen := map[string]bool{}
	method := "squash"
	for {
		if seen[sha] {
			return runtimeError("cycle in first-parent merge history")
		}
		seen[sha] = true
		v, err := read("repos/"+repo+"/commits/"+sha, false)
		if err != nil {
			return err
		}
		commit, ok := v.(*pyjson.Object)
		if !ok || !pyjson.Equal(commit.Get("sha"), sha) {
			return runtimeError("malformed merge commit")
		}
		parents, ok := commit.Get("parents").([]any)
		if !ok {
			return runtimeError("missing commit parents")
		}
		if len(landed) == 0 && len(parents) >= 2 {
			landed = append(landed, sha)
			method = "merge"
			parent := objectOrEmpty(parents[0]).Get("sha")
			if !validSHA(parent) {
				return runtimeError("malformed first parent")
			}
			f.BaseSHA = text(parent)
			break
		}
		pulls, err := read("repos/"+repo+"/commits/"+sha+"/pulls?per_page=100", true)
		if err != nil {
			return err
		}
		list, ok := pulls.([]any)
		if !ok {
			return runtimeError("malformed commit pulls")
		}
		linked := false
		for _, pull := range list {
			p, ok := pull.(*pyjson.Object)
			if !ok || p.Get("number") == nil {
				return runtimeError("malformed commit PR association")
			}
			linked = linked || pyjson.Equal(p.Get("number"), f.PRNumber)
		}
		if !linked {
			if len(landed) == 0 {
				// GitHub may discard rebase associations. Retain the known landed tip.
				landed = append(landed, sha)
				if len(parents) != 1 || !validSHA(objectOrEmpty(parents[0]).Get("sha")) {
					return runtimeError("missing landed commit parent")
				}
				f.BaseSHA = text(objectOrEmpty(parents[0]).Get("sha"))
				fmt.Fprintf(warnings, "WARN: merge %s#%s: GitHub no longer links landed commit %s; storing only commits found (method may be incomplete)\n", repo, pyjson.Str(f.PRNumber), sha)
			} else {
				f.BaseSHA = sha
				// A missing association is also the normal boundary. GitHub does not
				// distinguish it from lost older rebase links, so surface that limitation.
				fmt.Fprintf(warnings, "WARN: merge %s#%s: landing walk stopped at unlinked commit %s; older rebase associations may be unavailable\n", repo, pyjson.Str(f.PRNumber), sha)
			}
			break
		}
		landed = append(landed, sha)
		if len(parents) == 0 {
			return runtimeError("landed sequence has no base parent")
		}
		parent := objectOrEmpty(parents[0]).Get("sha")
		if !validSHA(parent) {
			return runtimeError("malformed first parent")
		}
		sha = text(parent)
	}
	if len(landed) > 1 {
		method = "rebase"
	}
	slices.Reverse(landed) // chronological first-parent order, oldest to newest
	f.LandingSHAs = landed
	f.MergeMethod = method
	if f.ObservedAt == "" {
		f.ObservedAt = store.PythonTimestamp(time.Now())
	}
	return nil
}
