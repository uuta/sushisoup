package prwatcher

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/prwatcher/internal/pyint"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

func DBSource(source string) string {
	switch source {
	case "inline":
		return "inline_review"
	case "comment":
		return "top_level"
	case "latest_review":
		return "review_body"
	}
	return "unknown"
}
func NormalizeLogin(login string) string {
	return strings.TrimSuffix(pytext.Lower(pytext.Strip(login)), "[bot]")
}

// Downgrade markers match whole words; must-fix signals retain substring matching.
var mustFixMarkers = []string{"must_fix", "must-fix", "must fix", "changes requested", "blocking", "blocker"}
var nonMustFixMarkers = []string{"optional", "non-blocking", "nonblocking", "nit:"}
var invalidMarkers = []string{}
var optionalMarkers = []string{"optional", "non-blocking", "nonblocking", "nit:", "nit"}
var forwardActionMarkers = []string{"must be addressed", "should be addressed", "needs to be addressed", "must be resolved", "should be resolved", "needs to be resolved", "must be fixed", "should be fixed", "needs to be fixed", "before merge", "before merging"}

func containsMarker(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// Punctuation-ending downgrade markers need only a leading boundary.
func containsWholeWordMarker(s string, markers []string) bool {
	for _, m := range markers {
		last, _ := utf8.DecodeLastRuneInString(m)
		for i := range s {
			if !strings.HasPrefix(s[i:], m) {
				continue
			}
			before, _ := utf8.DecodeLastRuneInString(s[:i])
			after, _ := utf8.DecodeRuneInString(s[i+len(m):])
			if !pytext.Word(before) && (!pytext.Word(last) || !pytext.Word(after)) {
				return true
			}
		}
	}
	return false
}
func normalizeBody(s string) string { return strings.ReplaceAll(pytext.Lower(s), "_", "-") }
func upper(s string) string         { return cases.Upper(language.Und).String(s) }

// regexRune implements Python re.IGNORECASE for these ASCII patterns without
// expanding characters (str.lower would turn İ into two code points).
func regexRune(r rune) rune {
	switch r {
	case 'İ', 'ı':
		return 'i'
	case 'ſ':
		return 's'
	case 'K':
		return 'k'
	}
	return unicode.ToLower(r)
}
func regexLiteral(s []rune, i int, literal string) (int, bool) {
	for _, r := range literal {
		if i >= len(s) || regexRune(s[i]) != r {
			return i, false
		}
		i++
	}
	return i, true
}
func wordBoundary(s []rune, i int) bool {
	return (i > 0 && pytext.Word(s[i-1])) != (i < len(s) && pytext.Word(s[i]))
}
func skipSpace(s []rune, i int) int {
	for i < len(s) && pytext.Space(s[i]) {
		i++
	}
	return i
}

// ImportanceValue ports \bimportance\s*:\s*(\d{1,4})\b, IGNORECASE.
func ImportanceValue(body string) *int {
	s := []rune(body)
	var best *int
	for i := 0; i < len(s); i++ {
		if !wordBoundary(s, i) {
			continue
		}
		j, ok := regexLiteral(s, i, "importance")
		if !ok {
			continue
		}
		j = skipSpace(s, j)
		if j >= len(s) || s[j] != ':' {
			continue
		}
		j = skipSpace(s, j+1)
		start := j
		for j < len(s) && j-start < 4 && pyint.Decimal(s[j]) {
			j++
		}
		if j == start || !wordBoundary(s, j) {
			continue
		}
		v, e := pyint.String(string(s[start:j]))
		if e != nil {
			continue
		}
		n, _ := strconv.Atoi(v)
		if best == nil || n > *best {
			best = &n
		}
		i = j - 1
	}
	return best
}

// hasBotMustFixSignal also ports \[\s*(?:possible bug|possible issue|security)\b.
func hasBotMustFixSignal(body string, threshold int) bool {
	s := []rune(body)
	for i, r := range s {
		if r != '[' {
			continue
		}
		j := skipSpace(s, i+1)
		for _, tag := range []string{"possible bug", "possible issue", "security"} {
			end, ok := regexLiteral(s, j, tag)
			if ok && wordBoundary(s, end) {
				return true
			}
		}
	}
	v := ImportanceValue(body)
	return v != nil && *v >= threshold
}

const DefaultReviewImportanceThreshold = 4

func BodyIsValidationCandidate(body string, threshold int) bool {
	normalized := normalizeBody(body)
	if containsWholeWordMarker(normalized, nonMustFixMarkers) {
		return false
	}
	if containsMarker(normalized, mustFixMarkers) {
		return true
	}
	if hasBotMustFixSignal(body, threshold) {
		return true
	}
	return containsMarker(normalized, forwardActionMarkers)
}
func DefaultValidateComment(c ReviewComment) string {
	if upper(c.State) == "CHANGES_REQUESTED" {
		return "needs_pm_validation"
	}
	body := pytext.Strip(c.Body)
	if body == "" {
		return "valid_optional"
	}
	normalized := normalizeBody(body)
	if containsMarker(normalized, invalidMarkers) {
		return "invalid"
	}
	if containsWholeWordMarker(normalized, optionalMarkers) {
		return "valid_optional"
	}
	return "needs_pm_validation"
}
func commentBody(item any) string {
	if o, ok := item.(*pyjson.Object); ok {
		return text(o.Get("body"))
	}
	return ""
}
func commentKey(prefix string, item *pyjson.Object, index int) string {
	for _, field := range []string{"id", "databaseId", "url"} {
		v := item.Get(field)
		if pyjson.Truthy(v) {
			return prefix + ":" + pyjson.Str(v)
		}
	}
	return fmt.Sprintf("%s:index-%d", prefix, index)
}
func ExtractMustFixReviewCommentKeys(data *pyjson.Object, threshold int) []string {
	keys := []string{}
	for _, pair := range [][2]string{{"comment", "comments"}, {"latest_review", "latestReviews"}} {
		values, _ := data.Get(pair[1]).([]any)
		for i, v := range values {
			item, ok := v.(*pyjson.Object)
			if !ok {
				continue
			}
			if upper(text(item.Get("state"))) == "CHANGES_REQUESTED" || BodyIsValidationCandidate(commentBody(item), threshold) {
				keys = append(keys, commentKey(pair[0], item, i))
			}
		}
	}
	return keys
}
func authorLoginType(item *pyjson.Object) (string, string) {
	author, ok := item.Get("user").(*pyjson.Object)
	if !ok {
		author, ok = item.Get("author").(*pyjson.Object)
	}
	if !ok {
		return "", ""
	}
	login, typ := text(author.Get("login")), text(author.Get("type"))
	if typ == "" && strings.HasSuffix(login, "[bot]") {
		typ = "Bot"
	}
	return login, typ
}
func CompletedReviewerLogins(data *pyjson.Object) []string {
	logins := []string{}
	seen := map[string]bool{}
	values, _ := data.Get("latestReviews").([]any)
	for _, v := range values {
		item, ok := v.(*pyjson.Object)
		if !ok {
			continue
		}
		state := upper(text(item.Get("state")))
		if state != "COMMENTED" && state != "APPROVED" && state != "CHANGES_REQUESTED" {
			continue
		}
		login, _ := authorLoginType(item)
		if login != "" && !seen[login] {
			seen[login] = true
			logins = append(logins, login)
		}
	}
	return logins
}
func (c *Client) FetchReviewComments(repo string, pr int) ([]ReviewComment, error) {
	what := fmt.Sprintf("gh api inline review comments for %s#%d", repo, pr)
	pages, e := c.APIPages(fmt.Sprintf("repos/%s/pulls/%d/comments?per_page=100", repo, pr), what)
	if e != nil {
		return nil, e
	}
	for _, page := range pages {
		if _, ok := page.([]any); !ok {
			return nil, runtimeError("%s returned a %s page, expected a list of inline review comments", what, pythonType(page))
		}
	}
	out := []ReviewComment{}
	for _, page := range pages {
		for _, v := range page.([]any) {
			item, ok := v.(*pyjson.Object)
			if !ok || item.Get("id") == nil {
				continue
			}
			login, typ := authorLoginType(item)
			line := item.Get("line")
			if line == nil {
				line = item.Get("original_line")
			}
			commit := item.Get("original_commit_id")
			if !pyjson.Truthy(commit) {
				commit = item.Get("commit_id")
			}
			reply, _ := item.Get("in_reply_to_id").(*big.Int)
			out = append(out, ReviewComment{CommentID: pyjson.Str(item.Get("id")), Body: commentBody(item), Source: "inline", Path: item.Get("path"), Line: line, Author: login, AuthorType: typ, CreatedAt: text(item.Get("created_at")), CommitSHA: text(commit), InReplyToID: reply})
		}
	}
	return out, nil
}
func TopLevelReviewComments(data *pyjson.Object, threshold int) []ReviewComment {
	out := []ReviewComment{}
	sawChangesRequested := false
	for _, pair := range [][2]string{{"comment", "comments"}, {"latest_review", "latestReviews"}} {
		values, _ := data.Get(pair[1]).([]any)
		for i, v := range values {
			item, ok := v.(*pyjson.Object)
			if !ok {
				continue
			}
			state := ""
			if pair[0] == "latest_review" {
				state = upper(text(item.Get("state")))
			}
			body := commentBody(item)
			if state != "CHANGES_REQUESTED" && !BodyIsValidationCandidate(body, threshold) {
				continue
			}
			if state == "CHANGES_REQUESTED" {
				sawChangesRequested = true
			}
			login, typ := authorLoginType(item)
			out = append(out, ReviewComment{CommentID: commentKey(pair[0], item, i), Body: body, Source: pair[0], Author: login, AuthorType: typ, State: state})
		}
	}
	if !sawChangesRequested && pyjson.Equal(data.Get("reviewDecision"), "CHANGES_REQUESTED") {
		out = append(out, ReviewComment{CommentID: "reviewDecision:CHANGES_REQUESTED", Source: "review_decision", State: "CHANGES_REQUESTED"})
	}
	return out
}
