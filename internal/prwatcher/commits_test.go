package prwatcher

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func commit(sha, date string) *pyjson.Object {
	return pyjson.O("sha", sha, "commit", pyjson.O("committer", pyjson.O("date", date)))
}

// app.pr_watcher.verify_addressed_commit: order and messages are contractual.
func TestVerifyAddressedCommit(t *testing.T) {
	sha := strings.Repeat("a", 40)
	reviewed := "2026-01-15T00:00:00Z"
	cases := []struct {
		name, input, date string
		reviewed          any
		path              any
		files             []string
		extra             []*pyjson.Object
		want              string
	}{
		{name: "full", input: sha},
		{name: "abbreviated", input: "aaaa"},
		{name: "case_insensitive", input: "AAAA"},
		{name: "not_on_pr", input: "deadbee", want: "commit deadbee is not in PR #45's ancestry on GitHub (checked 1 PR commits): a commit that is not on the PR cannot have addressed this comment"},
		{name: "ambiguous", input: "a", extra: []*pyjson.Object{commit("abc2220000000000000000000000000000000000", "")}, want: "commit sha a is ambiguous: it prefix-matches 2 commits on PR #45 (aaaaaaaaaaaa, abc222000000); record the full sha"},
		{name: "pre_existing", input: sha, date: "2026-01-01T00:00:00Z", want: "commit aaaaaaaaaaaa (2026-01-01T00:00:00+00:00) does not postdate the review (2026-01-15T00:00:00+00:00): it is a pre-existing commit and cannot have addressed this comment"},
		{name: "equal_time", input: sha, date: reviewed, want: "commit aaaaaaaaaaaa (2026-01-15T00:00:00+00:00) does not postdate the review (2026-01-15T00:00:00+00:00): it is a pre-existing commit and cannot have addressed this comment"},
		{name: "wrong_file", input: sha, path: "lib/a.dart", files: []string{"README.md", "other.dart"}, want: "commit aaaaaaaaaaaa does not touch lib/a.dart, the file this comment is anchored to (it touches 2 other file(s))"},
		{name: "missing_sha", want: "no commit sha was recorded for this 'addressed' comment"},
		{name: "blank_sha", input: " \x1c ", want: "no commit sha was recorded for this 'addressed' comment"},
		{name: "pathless", input: sha},
		{name: "naive", input: sha, reviewed: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)},
		{name: "no_review_time", input: sha, reviewed: "bad", want: "commit aaaaaaaaaaaa cannot be verified: the comment has no usable review timestamp to compare against"},
		{name: "no_commit_date", input: sha, date: "bad", want: "commit aaaaaaaaaaaa has no commit date on GitHub, so it cannot be shown to postdate the review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			commits := NewMockCommitFetcher(t)
			files := NewMockFileFetcher(t)
			date := tc.date
			if date == "" {
				date = "2026-02-01T00:00:00Z"
			}
			review := tc.reviewed
			if review == nil {
				review = reviewed
			}
			if tc.name != "missing_sha" && tc.name != "blank_sha" {
				commits.EXPECT().FetchPRCommits("o/r", 45).Return(append([]*pyjson.Object{commit(sha, date)}, tc.extra...), nil).Once()
			}
			if tc.path != nil {
				files.EXPECT().FetchCommitFiles("o/r", sha).Return(tc.files, nil).Once()
			}
			got, e := VerifyAddressedCommit("o/r", 45, tc.input, review, tc.path, commits, files)
			if tc.want != "" {
				require.EqualError(t, e, tc.want)
				require.True(t, reviewprotocol.IsClass(e, reviewprotocol.ClassValueError))
			} else {
				require.NoError(t, e)
				require.Equal(t, sha, got)
			}
		})
	}
	t.Run("transient", func(t *testing.T) {
		c := NewMockCommitFetcher(t)
		f := NewMockFileFetcher(t)
		e := runtimeError("gh api exploded")
		c.EXPECT().FetchPRCommits("o/r", 45).Return(nil, e).Once()
		_, got := VerifyAddressedCommit("o/r", 45, sha, reviewed, "a", c, f)
		require.Same(t, e, got)
	})
}

// app.pr_watcher.fetch_pr_commits / fetch_commit_files.
func TestFetchPRCommitsAndFiles(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		files            bool
		count            int
		code             int
	}{
		{name: "commits_pagination", body: `[[{"sha":"a"},null,4],[{"sha":"c"}]]`, count: 2},
		{name: "commits_non_page", body: `{}`, want: "gh api PR commits for o/r#45 returned dict, expected --slurp's outer array of pages"},
		{name: "commits_wrong_page", body: `[[],{}]`, want: "gh api PR commits for o/r#45 returned a dict page, expected a list of commits"},
		{name: "commits_failure", code: 1, want: "gh api PR commits for o/r#45 failed (exit 1): rate limited"},
		{name: "files_names", files: true, body: `[{"files":[{"filename":"a"},{"filename":"b"}]}]`, count: 2},
		{name: "files_pagination", files: true, body: `[{"files":[{"filename":"a"}]},{"files":[{"filename":"b"}]}]`, count: 2},
		{name: "files_wrong_page", files: true, body: `[{},[]]`, want: "gh api commit a for o/r returned a list page, expected a commit object"},
		{name: "files_unparseable", files: true, body: `<html>`, want: "gh api commit a for o/r returned unparseable JSON:"},
		{name: "files_skip_malformed", files: true, body: `[{"files":null},{"files":[null,{}, {"filename":0},{"filename":7}]}]`, count: 1},
		{name: "unicode", body: string([]byte{255}), want: "gh output is not UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewMockGitHub(t)
			url := "repos/o/r/pulls/45/commits?per_page=100"
			if tc.files {
				url = "repos/o/r/commits/a"
			}
			g.EXPECT().Run([]string{"gh", "api", "--paginate", "--slurp", url}).Return(Result{Out: tc.body, Err: " rate limited\n", Code: tc.code}, nil).Once()
			c := Client{GitHub: g}
			var count int
			var e error
			if tc.files {
				var v []string
				v, e = c.FetchCommitFiles("o/r", "a")
				count = len(v)
				if e == nil && tc.count == 2 {
					require.Equal(t, []string{"a", "b"}, v)
				}
			} else {
				var v []*pyjson.Object
				v, e = c.FetchPRCommits("o/r", 45)
				count = len(v)
				if e == nil && tc.count == 2 {
					require.Equal(t, "c", v[1].Get("sha"))
				}
			}
			if tc.want != "" {
				require.ErrorContains(t, e, tc.want)
				if tc.name == "unicode" {
					require.True(t, reviewprotocol.IsClass(e, reviewprotocol.ClassUnicodeDecodeError))
				}
			} else {
				require.NoError(t, e)
				require.Equal(t, tc.count, count)
			}
		})
	}
	t.Run("later_page_verifies", func(t *testing.T) {
		g := NewMockGitHub(t)
		g.EXPECT().Run([]string{"gh", "api", "--paginate", "--slurp", "repos/o/r/pulls/45/commits?per_page=100"}).Return(Result{Out: `[[{"sha":"a"}],[{"sha":"cccc","commit":{"committer":{"date":"2026-02-01"}}}]]`}, nil).Once()
		c := Client{GitHub: g}
		got, e := VerifyAddressedCommit("o/r", 45, "cc", "2026-01-15", nil, &c, &c)
		require.NoError(t, e)
		require.Equal(t, "cccc", got)
	})
}

func TestLiveVerifierCaches(t *testing.T) {
	c := NewMockCommitFetcher(t)
	f := NewMockFileFetcher(t)
	c.EXPECT().FetchPRCommits("o/r", 45).Return([]*pyjson.Object{commit("aaaa", "2026-02-01")}, nil).Twice()
	c.EXPECT().FetchPRCommits("o/r", 46).Return([]*pyjson.Object{commit("aaaa", "2026-02-01")}, nil).Once()
	c.EXPECT().FetchPRCommits("o/s", 45).Return([]*pyjson.Object{commit("aaaa", "2026-02-01")}, nil).Once()
	f.EXPECT().FetchCommitFiles("o/r", "aaaa").Return([]string{"a"}, nil).Twice()
	f.EXPECT().FetchCommitFiles("o/s", "aaaa").Return([]string{"a"}, nil).Once()
	sha, at, path := "aa", "2026-01-15", "a"
	verify := BuildLiveVerifier(c, f)
	for range 3 {
		_, e := verify("o/r", 45, sha, at, path)
		require.NoError(t, e)
	}
	_, e := verify("o/r", 46, sha, at, path)
	require.NoError(t, e)
	_, e = verify("o/s", 45, sha, at, path)
	require.NoError(t, e)
	_, e = BuildLiveVerifier(c, f)("o/r", 45, sha, at, path)
	require.NoError(t, e)
}

func TestCommitDateFallbackAndVerificationOrder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		review any
		info   any
		want   string
	}{
		{"author_fallback", "2026-01-15", pyjson.O("committer", pyjson.O("date", "bad"), "author", pyjson.O("date", "2026-02-01")), ""},
		{"committer_preferred", "2026-01-15", pyjson.O("committer", pyjson.O("date", "2026-01-01"), "author", pyjson.O("date", "2026-02-01")), "does not postdate"},
		{"review_before_commit", nil, nil, "no usable review timestamp"},
		{"missing_commit_date", "2026-01-15", nil, "no commit date"},
		{"utc_overflow", "0001-01-01T00:00+01:00", nil, "date value out of range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewMockCommitFetcher(t)
			f := NewMockFileFetcher(t)
			c.EXPECT().FetchPRCommits("o/r", 45).Return([]*pyjson.Object{pyjson.O("sha", "aaaa", "commit", tc.info)}, nil).Once()
			got, e := VerifyAddressedCommit("o/r", 45, "a", tc.review, nil, c, f)
			if tc.want == "" {
				require.NoError(t, e)
				require.Equal(t, "aaaa", got)
			} else {
				require.ErrorContains(t, e, tc.want)
			}
		})
	}
	t.Run("ambiguous_first_five", func(t *testing.T) {
		c := NewMockCommitFetcher(t)
		f := NewMockFileFetcher(t)
		list := []*pyjson.Object{}
		for _, s := range []string{"aaa111111111xxx", "aaa222222222xxx", "aaa333333333xxx", "aaa444444444xxx", "aaa555555555xxx", "aaa666666666xxx"} {
			list = append(list, commit(s, ""))
		}
		c.EXPECT().FetchPRCommits("o/r", 45).Return(list, nil).Once()
		_, e := VerifyAddressedCommit("o/r", 45, "aaa", nil, nil, c, f)
		require.EqualError(t, e, "commit sha aaa is ambiguous: it prefix-matches 6 commits on PR #45 (aaa111111111, aaa222222222, aaa333333333, aaa444444444, aaa555555555); record the full sha")
	})
	t.Run("file_error_class", func(t *testing.T) {
		c := NewMockCommitFetcher(t)
		f := NewMockFileFetcher(t)
		c.EXPECT().FetchPRCommits("o/r", 45).Return([]*pyjson.Object{commit("aaaa", "2026-02-01")}, nil).Once()
		e := reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "bad bytes")
		f.EXPECT().FetchCommitFiles("o/r", "aaaa").Return(nil, e).Once()
		_, got := VerifyAddressedCommit("o/r", 45, "a", "2026-01-15", "file", c, f)
		require.Same(t, e, got)
	})
}
