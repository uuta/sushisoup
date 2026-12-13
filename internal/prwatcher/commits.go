package prwatcher

import (
	"fmt"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

type CommitFetcher interface {
	FetchPRCommits(string, int) ([]*pyjson.Object, error)
}
type FileFetcher interface {
	FetchCommitFiles(string, string) ([]string, error)
}

func (c *Client) FetchPRCommits(repo string, pr int) ([]*pyjson.Object, error) {
	what := fmt.Sprintf("gh api PR commits for %s#%d", repo, pr)
	pages, e := c.APIPages(fmt.Sprintf("repos/%s/pulls/%d/commits?per_page=100", repo, pr), what)
	if e != nil {
		return nil, e
	}
	commits := []*pyjson.Object{}
	for _, v := range pages {
		page, ok := v.([]any)
		if !ok {
			return nil, runtimeError("%s returned a %s page, expected a list of commits", what, pythonType(v))
		}
		for _, v := range page {
			if o, ok := v.(*pyjson.Object); ok {
				commits = append(commits, o)
			}
		}
	}
	return commits, nil
}

func (c *Client) FetchCommitFiles(repo, sha string) ([]string, error) {
	what := fmt.Sprintf("gh api commit %s for %s", sha, repo)
	pages, e := c.APIPages(fmt.Sprintf("repos/%s/commits/%s", repo, sha), what)
	if e != nil {
		return nil, e
	}
	files := []string{}
	for _, v := range pages {
		page, ok := v.(*pyjson.Object)
		if !ok {
			return nil, runtimeError("%s returned a %s page, expected a commit object", what, pythonType(v))
		}
		entries, _ := page.Get("files").([]any)
		for _, v := range entries {
			if f, ok := v.(*pyjson.Object); ok && pyjson.Truthy(f.Get("filename")) {
				files = append(files, pyjson.Str(f.Get("filename")))
			}
		}
	}
	return files, nil
}

func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// VerifyAddressedCommit follows app.pr_watcher's ancestry, date, file order.
// Returned GitHub errors retain their Python class, including UnicodeDecodeError.
func VerifyAddressedCommit(repo string, pr int, commitSHA, reviewTimestamp, originalPath any, fetchCommits CommitFetcher, fetchFiles FileFetcher) (string, error) {
	sha := pytext.Strip(text(commitSHA))
	if sha == "" {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "no commit sha was recorded for this 'addressed' comment")
	}
	commits, e := fetchCommits.FetchPRCommits(repo, pr)
	if e != nil {
		return "", e
	}
	matches := []*pyjson.Object{}
	for _, c := range commits {
		if strings.HasPrefix(pytext.Lower(text(c.Get("sha"))), pytext.Lower(sha)) {
			matches = append(matches, c)
		}
	}
	bad := func(format string, args ...any) (string, error) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf(format, args...))
	}
	if len(matches) == 0 {
		return bad("commit %s is not in PR #%d's ancestry on GitHub (checked %d PR commits): a commit that is not on the PR cannot have addressed this comment", sha, pr, len(commits))
	}
	if len(matches) > 1 {
		shown := []string{}
		for _, c := range matches[:min(5, len(matches))] {
			shown = append(shown, firstRunes(pyjson.Str(c.Get("sha")), 12))
		}
		return bad("commit sha %s is ambiguous: it prefix-matches %d commits on PR #%d (%s); record the full sha", sha, len(matches), pr, strings.Join(shown, ", "))
	}
	c := matches[0]
	full := text(c.Get("sha"))
	if full == "" {
		full = sha
	}
	short := firstRunes(full, 12)
	reviewed, ok := parseTimestamp(reviewTimestamp)
	if reviewed.Year() < 1 || reviewed.Year() > 9999 {
		return "", reviewprotocol.NewError(reviewprotocol.ClassOverflowError, "date value out of range")
	}
	if !ok {
		return bad("commit %s cannot be verified: the comment has no usable review timestamp to compare against", short)
	}
	var date any
	if info, ok := c.Get("commit").(*pyjson.Object); ok {
		for _, role := range []string{"committer", "author"} {
			if who, ok := info.Get(role).(*pyjson.Object); ok {
				if t, ok := parseTimestamp(who.Get("date")); ok {
					date = t
					break
				} else if t.Year() < 1 || t.Year() > 9999 {
					return "", reviewprotocol.NewError(reviewprotocol.ClassOverflowError, "date value out of range")
				}
			}
		}
	}
	committed, ok := parseTimestamp(date)
	if !ok {
		return bad("commit %s has no commit date on GitHub, so it cannot be shown to postdate the review", short)
	}
	if !committed.After(reviewed) {
		return bad("commit %s (%s) does not postdate the review (%s): it is a pre-existing commit and cannot have addressed this comment", short, store.PythonTimestamp(committed), store.PythonTimestamp(reviewed))
	}
	path := pytext.Strip(text(originalPath))
	if path != "" {
		files, e := fetchFiles.FetchCommitFiles(repo, full)
		if e != nil {
			return "", e
		}
		found := false
		for _, f := range files {
			if f == path {
				found = true
				break
			}
		}
		if !found {
			return bad("commit %s does not touch %s, the file this comment is anchored to (it touches %d other file(s))", short, path, len(files))
		}
	}
	return full, nil
}

func (c *Client) VerifyAddressedCommit(repo string, pr int, sha, review, path string) (string, error) {
	return VerifyAddressedCommit(repo, pr, sha, review, path, c, c)
}

type AddressedVerifier func(string, int, string, string, string) (string, error)

// BuildLiveVerifier creates fresh caches for exactly one watcher pass. Failed
// fetches are not cached, matching Python's assignment only after success.
func BuildLiveVerifier(commits CommitFetcher, files FileFetcher) AddressedVerifier {
	cached := &commitCache{commits: commits, files: files, byPR: map[prCacheKey][]*pyjson.Object{}, bySHA: map[shaCacheKey][]string{}}
	return func(repo string, pr int, sha, at, path string) (string, error) {
		return VerifyAddressedCommit(repo, pr, sha, at, path, cached, cached)
	}
}

type prCacheKey struct {
	repo string
	pr   int
}
type shaCacheKey struct{ repo, sha string }
type commitCache struct {
	commits CommitFetcher
	files   FileFetcher
	byPR    map[prCacheKey][]*pyjson.Object
	bySHA   map[shaCacheKey][]string
}

func (c *commitCache) FetchPRCommits(repo string, pr int) ([]*pyjson.Object, error) {
	key := prCacheKey{repo, pr}
	if v, ok := c.byPR[key]; ok {
		return v, nil
	}
	v, e := c.commits.FetchPRCommits(repo, pr)
	if e == nil {
		c.byPR[key] = v
	}
	return v, e
}
func (c *commitCache) FetchCommitFiles(repo, sha string) ([]string, error) {
	key := shaCacheKey{repo, sha}
	if v, ok := c.bySHA[key]; ok {
		return v, nil
	}
	v, e := c.files.FetchCommitFiles(repo, sha)
	if e == nil {
		c.bySHA[key] = v
	}
	return v, e
}
