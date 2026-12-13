// Package reviewprotocol owns the pure review-time semantics used by the Go
// worker. Python library consumers continue to use app.review_protocol.
package reviewprotocol

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
)

const VerificationFollowup = "Engineer follow-up: complete the outstanding verification before a clean review."
const ManagerProtocol = "serial-manager-dispositions/v2"

var supervisor = regexp.MustCompile(`supervisor[- ]owned|do not block review|supervisor (?:verifies|checks)`)

// These finite alternatives are expanded in Python's regex preference order:
// optional suffixes are greedy, but a failing boundary must try the next choice.
var keywords = []string{"missing", "absent", "required"}
var strictDependencies = []string{
	"local tests", "local test", "unit tests", "unit test", "test files", "test file",
	"worktree files", "worktree file", "worktree",
	"sha-256 hashes", "sha-256 hash", "sha256 hashes", "sha256 hash", "hashes", "hash",
}
var dependencies = []string{
	"local tests", "local test", "unit tests", "unit test",
	"test files", "test file", "test results", "test result", "test evidence",
	"worktree files", "worktree file", "worktree",
	"sha-256 hashes", "sha-256 hash", "sha256 hashes", "sha256 hash", "hashes", "hash",
}
var prCI = []string{
	"pr's own ci", "pr's ci", "pr’s own ci", "pr’s ci", "pr own ci", "pr ci",
	"pull request's own ci", "pull request's ci", "pull request’s own ci", "pull request’s ci", "pull request own ci", "pull request ci",
}
var ciFacts = regexp.MustCompile(`ci (?:job )?(?:durations?|timing|ordering)`)

// bounded applies Python's Unicode word predicate while choosing a match, so a
// greedy alternative cannot hide a shorter, bounded one ("worktree filesystem").
// All alternatives start and end with word characters and match nonempty text.
func bounded(alternatives []string, s string) [][2]int {
	var result [][2]int
	for start := 0; start < len(s); {
		end := start
		if !wordBefore(s, start) {
			for _, alternative := range alternatives {
				candidateEnd := start + len(alternative)
				if strings.HasPrefix(s[start:], alternative) && !wordAfter(s, candidateEnd) {
					end = candidateEnd
					result = append(result, [2]int{start, end})
					break
				}
			}
		}
		if end > start {
			start = end
		} else {
			_, size := utf8.DecodeRuneInString(s[start:])
			start += size
		}
	}
	return result
}
func wordBefore(s string, index int) bool {
	if index == 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s[:index])
	return pytext.Word(r)
}
func wordAfter(s string, index int) bool {
	if index == len(s) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s[index:])
	return pytext.Word(r)
}
func firstDependency(s string, words, items [][2]int) *[2]int {
	for _, word := range words {
		for _, item := range items {
			if item[0] >= word[1] && !strings.ContainsRune(s[word[1]:item[0]], '\n') {
				found := item
				return &found
			}
		}
	}
	return nil
}
func ExternalRequirement(value any) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	text = pytext.Fold(text)
	if supervisor.MatchString(text) {
		return true
	}
	words := bounded(keywords, text)
	if firstDependency(text, words, bounded(strictDependencies, text)) != nil {
		return false
	}
	local := firstDependency(text, words, bounded(dependencies, text))
	remote := bounded(prCI, text)
	if local != nil {
		dependency := text[local[0]:local[1]]
		remoteResults := (dependency == "test result" || dependency == "test results" || dependency == "test evidence") && len(remote) > 0 && remote[0][0] < local[0]
		if !remoteResults {
			return false
		}
	}
	return len(remote) > 0 || ciFacts.MatchString(text)
}

// SummaryRestatement implements the protocol's literal candidate-ID boundary,
// with '-' included in the excluded neighboring characters.
func SummaryRestatement(summary string, ids []string) bool {
	summary = pytext.Fold(summary)
	if !strings.Contains(summary, "accepted") && !strings.Contains(summary, "rejected") && !strings.Contains(summary, "escalated") {
		return false
	}
	for _, id := range ids {
		id = pytext.Fold(pytext.Strip(id))
		if id == "" {
			continue
		}
		for start := 0; start <= len(summary); {
			at := strings.Index(summary[start:], id)
			if at < 0 {
				break
			}
			at += start
			end := at + len(id)
			left := wordBefore(summary, at) || at > 0 && summary[at-1] == '-'
			right := wordAfter(summary, end) || end < len(summary) && summary[end] == '-'
			if !left && !right {
				return true
			}
			start = at + 1
		}
	}
	return false
}

func NormalizeExternalRequirements(document *pyjson.Object, lenses ...*pyjson.Object) *pyjson.Object {
	_, present := document.Lookup("unverifiable_external")
	hasExternal := present
	for _, lens := range lenses {
		if _, ok := lens.Lookup("unverifiable_external"); ok {
			hasExternal = true
		}
	}
	if !hasExternal {
		return document
	}
	verification, ok := document.Get("verification").([]any)
	if !ok {
		return document
	}
	external := []any{}
	if present {
		values, ok := document.Get("unverifiable_external").([]any)
		if !ok {
			return document
		}
		external = append(external, values...)
	}
	seen := map[string]bool{}
	for _, value := range external {
		text, ok := value.(string)
		if !ok || pytext.Strip(text) == "" || seen[text] {
			return document
		}
		seen[text] = true
	}
	local := []any{}
	for _, value := range verification {
		if ExternalRequirement(value) {
			external = append(external, value)
		} else {
			local = append(local, value)
		}
	}
	for _, lens := range lenses {
		if values, ok := lens.Get("unverifiable_external").([]any); ok {
			external = append(external, values...)
		}
		if values, ok := lens.Get("verification").([]any); ok {
			for _, value := range values {
				if ExternalRequirement(value) {
					external = append(external, value)
				}
			}
		}
	}
	result := document.Copy()
	if len(external) > 0 || present {
		unique := []any{}
		seen = map[string]bool{}
		for _, value := range external {
			text, ok := value.(string)
			if !ok {
				return document
			}
			if !seen[text] {
				seen[text] = true
				unique = append(unique, text)
			}
		}
		result.Set("unverifiable_external", unique)
	}
	result.Set("verification", local)
	dispositions := []any{}
	valid := true
	escalated := false
	if value, exists := document.Lookup("dispositions"); exists {
		dispositions, valid = value.([]any)
	}
	for _, value := range dispositions {
		item, ok := value.(*pyjson.Object)
		if !ok {
			valid = false
			break
		}
		if item.Get("disposition") == "escalated" {
			escalated = true
		}
	}
	if len(external) > 0 && result.Get("status") == "blocked" && result.Get("blocker_kind") == "verification" && len(local) == 0 && valid && !escalated {
		findings, _ := result.Get("must_fix").([]any)
		status := "clean"
		if len(findings) > 0 {
			status = "fix_required"
		}
		result.Set("status", status)
		result.Set("blocker_kind", nil)
	}
	if pyjson.Equal(result, document) {
		return document
	}
	return result
}
