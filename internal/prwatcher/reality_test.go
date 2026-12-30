package prwatcher

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// REVIEW_THREADS_GRAPHQL_QUERY in app/pr_watcher.py; byte-for-byte including newlines.
const threadQueryLiteral = `
query($owner:String!,$name:String!,$pr:Int!,$cursor:String){
  repository(owner:$owner,name:$name){
    pullRequest(number:$pr){
      reviewThreads(first:100,after:$cursor){
        pageInfo{ hasNextPage endCursor }
        nodes{
          id
          isResolved
          isOutdated
          comments(first:100){
            pageInfo{ hasNextPage endCursor }
            nodes{ databaseId }
          }
        }
      }
    }
  }
}
`

// REVIEW_THREAD_COMMENTS_GRAPHQL_QUERY in app/pr_watcher.py; byte-for-byte including newlines.
const commentQueryLiteral = `
query($id:ID!,$cursor:String){
  node(id:$id){
    ... on PullRequestReviewThread{
      comments(first:100,after:$cursor){
        pageInfo{ hasNextPage endCursor }
        nodes{ databaseId }
      }
    }
  }
}
`

func threadArgs(cursor string) []string {
	a := []string{"gh", "api", "graphql", "-f", "query=" + threadQueryLiteral, "-f", "owner=o", "-f", "name=r", "-F", "pr=45"}
	if cursor != "" {
		a = append(a, "-f", "cursor="+cursor)
	}
	return a
}
func commentArgs(cursor string) []string {
	return []string{"gh", "api", "graphql", "-f", "query=" + commentQueryLiteral, "-f", "id=T", "-f", "cursor=" + cursor}
}
func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, e := pyjson.EncodeEvidence(v, pyjson.ASCII)
	require.NoError(t, e)
	return string(b)
}
func connection(nodes []any, next any, cursor any) *pyjson.Object {
	return pyjson.O("nodes", nodes, "pageInfo", pyjson.O("hasNextPage", next, "endCursor", cursor))
}
func threadNode(ids []any, resolved, outdated any) *pyjson.Object {
	nodes := []any{}
	for _, id := range ids {
		nodes = append(nodes, pyjson.O("databaseId", id))
	}
	return pyjson.O("id", "T", "isResolved", resolved, "isOutdated", outdated, "comments", connection(nodes, false, nil))
}
func threadPage(t *testing.T, nodes []any, next any, cursor any) string {
	return jsonText(t, pyjson.O("data", pyjson.O("repository", pyjson.O("pullRequest", pyjson.O("reviewThreads", connection(nodes, next, cursor))))))
}
func TestFetchReviewThreads(t *testing.T) {
	t.Run("parses_threads_and_comment_database_ids", func(t *testing.T) {
		c, g, _ := client(t)
		n := threadNode([]any{big.NewInt(111), big.NewInt(112), true, false, 1.5, 2.0, "113", nil, new(big.Int).Lsh(big.NewInt(1), 100)}, "false", []any{1})
		expect(g, threadArgs(""), 0, threadPage(t, []any{nil, n, threadNode([]any{222}, false, true)}, false, nil), "")
		got, e := c.FetchReviewThreads("o/r", 45)
		require.NoError(t, e)
		require.Len(t, got, 2)
		require.True(t, got[0].IsResolved)
		require.True(t, got[0].IsOutdated)
		require.Equal(t, "T", got[0].ThreadID)
		require.Equal(t, []*big.Int{big.NewInt(111), big.NewInt(112), new(big.Int).Lsh(big.NewInt(1), 100)}, got[0].CommentIDs)
		require.False(t, got[1].IsResolved)
		require.True(t, got[1].IsOutdated)
	})
	t.Run("pages_through_every_thread", func(t *testing.T) {
		c, g, _ := client(t)
		expect(g, threadArgs(""), 0, threadPage(t, []any{threadNode([]any{1}, false, false)}, true, "CURSOR1"), "")
		expect(g, threadArgs("CURSOR1"), 0, threadPage(t, []any{threadNode([]any{2}, true, false)}, false, nil), "")
		got, e := c.FetchReviewThreads("o/r", 45)
		require.NoError(t, e)
		require.Len(t, got, 2)
		require.Equal(t, big.NewInt(2), got[1].CommentIDs[0])
	})
	t.Run("thread_comments_beyond_one_page_are_fetched", func(t *testing.T) {
		c, g, _ := client(t)
		n := threadNode([]any{111}, true, false)
		n.Set("comments", connection([]any{pyjson.O("databaseId", 111)}, true, "CMT1"))
		expect(g, threadArgs(""), 0, threadPage(t, []any{n}, false, nil), "")
		expect(g, commentArgs("CMT1"), 0, jsonText(t, pyjson.O("data", pyjson.O("node", pyjson.O("comments", connection([]any{pyjson.O("databaseId", 222)}, false, nil))))), "")
		got, e := c.FetchReviewThreads("o/r", 45)
		require.NoError(t, e)
		require.Equal(t, []*big.Int{big.NewInt(111), big.NewInt(222)}, got[0].CommentIDs)
	})
	for _, inner := range []bool{false, true} {
		for _, cursor := range []any{nil, "", 123} {
			t.Run(fmt.Sprintf("partial_%v_%v", inner, cursor), func(t *testing.T) {
				c, g, _ := client(t)
				var raw string
				if inner {
					n := threadNode(nil, true, false)
					n.Set("comments", connection(nil, true, cursor))
					raw = threadPage(t, []any{n}, false, nil)
				} else {
					raw = threadPage(t, nil, true, cursor)
				}
				expect(g, threadArgs(""), 0, raw, "")
				_, e := c.FetchReviewThreads("o/r", 45)
				class(t, e, "RuntimeError")
				what := "gh api graphql reviewThreads for o/r#45"
				if inner {
					what = "gh api graphql thread T comments for o/r#45"
				}
				require.EqualError(t, e, what+" reports hasNextPage but returned no usable endCursor; refusing to treat a partial result as complete")
			})
		}
	}
	t.Run("repository_without_slash", func(t *testing.T) {
		c, _, _ := client(t)
		_, e := c.FetchReviewThreads("repo", 45)
		class(t, e, "RuntimeError")
		require.EqualError(t, e, "repository 'repo' is not in owner/name form")
	})
}

func TestThreadFailures(t *testing.T) {
	// fetch_review_threads / _raise_on_graphql_errors / _next_cursor exact messages.
	what := "gh api graphql reviewThreads for o/r#45"
	for _, tt := range []struct {
		name, raw, want string
		code            int
	}{
		{"call_failure", "", what + " failed (exit 1): Could not resolve host", 1},
		{"graphql_errors", `{"errors":[{"message":"bad query"}],"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`, what + ` returned errors: [{"message": "bad query"}]`, 0},
		{"non_object", `["中",true,null]`, what + ` returned errors: ["\u4e2d", true, null]`, 0},
		{"no_connection", `{}`, what + " returned no reviewThreads", 0},
		{"bad_nodes", `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":{}}}}}}`, what + " returned malformed reviewThreads nodes", 0},
		{"no_page_info", `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[]}}}}}`, what + " returned no pageInfo", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, threadArgs(""), tt.code, tt.raw, " Could not resolve host ")
			_, e := c.FetchReviewThreads("o/r", 45)
			class(t, e, "RuntimeError")
			require.EqualError(t, e, tt.want)
		})
	}
	for _, raw := range []string{"<html>502</html>", string([]byte{255}), strings.Repeat("1", 4301)} {
		t.Run("decode_"+fmt.Sprint(len(raw)), func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, threadArgs(""), 0, raw, "")
			_, e := c.FetchReviewThreads("o/r", 45)
			switch raw {
			case "<html>502</html>":
				class(t, e, "RuntimeError")
				require.Contains(t, e.Error(), what+" returned unparseable JSON: ")
			case string([]byte{255}):
				class(t, e, "UnicodeDecodeError")
			default:
				class(t, e, "ValueError")
			}
		})
	}
	t.Run("ascii_error_slice", func(t *testing.T) {
		c, g, _ := client(t)
		expect(g, threadArgs(""), 0, `{"errors":["`+strings.Repeat("中", 100)+`"]}`, "")
		_, e := c.FetchReviewThreads("o/r", 45)
		want := `["` + strings.Repeat(`\u4e2d`, 100) + `"]`
		require.EqualError(t, e, what+" returned errors: "+want[:400])
	})
	for _, tt := range []struct {
		name, raw, want string
		code            int
	}{
		{"call_failure", "", "gh api graphql thread T comments for o/r#45 failed (exit 1): boom", 1},
		{"errors", `{"errors":["boom"]}`, `gh api graphql thread T comments for o/r#45 returned errors: ["boom"]`, 0},
		{"missing", `{}`, "gh api graphql thread T comments for o/r#45 returned no comments connection", 0},
	} {
		t.Run("inner_"+tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			n := threadNode(nil, true, false)
			n.Set("comments", connection(nil, true, "CMT1"))
			expect(g, threadArgs(""), 0, threadPage(t, []any{n}, false, nil), "")
			expect(g, commentArgs("CMT1"), tt.code, tt.raw, "boom")
			_, e := c.FetchReviewThreads("o/r", 45)
			require.EqualError(t, e, tt.want)
		})
	}
}
func TestThreadPageLimits(t *testing.T) {
	for _, inner := range []bool{false, true} {
		t.Run(fmt.Sprint(inner), func(t *testing.T) {
			c, g, _ := client(t)
			if inner {
				n := threadNode(nil, true, false)
				n.Set("comments", connection(nil, true, "cursor"))
				expect(g, threadArgs(""), 0, threadPage(t, []any{n}, false, nil), "")
				g.EXPECT().Run(commentArgs("cursor")).Return(Result{Out: jsonText(t, pyjson.O("data", pyjson.O("node", pyjson.O("comments", connection(nil, true, "cursor")))))}, nil).Times(20)
			} else {
				expect(g, threadArgs(""), 0, threadPage(t, []any{}, true, "cursor"), "")
				g.EXPECT().Run(threadArgs("cursor")).Return(Result{Out: threadPage(t, []any{}, true, "cursor")}, nil).Times(19)
			}
			_, e := c.FetchReviewThreads("o/r", 45)
			want := "gh api graphql reviewThreads for o/r#45 exceeded 20 pages; refusing to page further"
			if inner {
				want = "gh api graphql thread T comments for o/r#45 exceeded 20 comment pages; refusing to page further"
			}
			require.EqualError(t, e, want)
		})
	}
}

var realityArgs = []string{"gh", "pr", "view", "45", "--repo", "o/r", "--json", "number,headRefName,state,createdAt,mergedAt,statusCheckRollup,reviewDecision,comments,latestReviews,mergeable,headRefOid,baseRefName,mergeCommit,mergedBy"}
var inlineArgs = []string{"gh", "api", "--paginate", "--slurp", "repos/o/r/pulls/45/comments?per_page=100"}

func realityData() *pyjson.Object {
	return pyjson.O("number", 45, "headRefName", "feat/12", "headRefOid", "abc", "baseRefName", "develop", "state", "OPEN", "statusCheckRollup", []any{}, "comments", []any{}, "latestReviews", []any{})
}
func realityReads(t *testing.T, g *MockGitHub, data *pyjson.Object, inline, threads string, threadCode int, checks, head string) {
	t.Helper()
	// fetch_pr_reality: enforce view -> inline -> threads -> checks -> head.
	a := g.EXPECT().Run(realityArgs).Return(Result{Out: jsonText(t, data)}, nil).Once()
	b := g.EXPECT().Run(inlineArgs).Return(Result{Out: inline}, nil).Once()
	d := g.EXPECT().Run(threadArgs("")).Return(Result{Out: threads, Code: threadCode, Err: "502 Bad Gateway"}, nil).Once()
	e := g.EXPECT().Run(checkArgs(true)).Return(Result{Out: checks}, nil).Once()
	mock.InOrder(a, b, d, e)
	last := e
	if checks == "[]" {
		f := g.EXPECT().Run(checkArgs(false)).Return(Result{Out: "[]"}, nil).Once()
		mock.InOrder(last, f)
		last = f
	}
	h := g.EXPECT().Run(headArgs).Return(Result{Out: jsonText(t, pyjson.O("headRefOid", head))}, nil).Once()
	mock.InOrder(last, h)
}
func TestFetchPrReality(t *testing.T) {
	for _, s := range []string{"Not Found", "Could not resolve to a PullRequest", "404"} {
		t.Run("absent_"+s, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, realityArgs, 1, "", s)
			r, e := c.FetchPRReality("o/r", 45, 4)
			require.NoError(t, e)
			require.False(t, r.Exists)
			require.Equal(t, "45", r.PRNumber)
			require.Equal(t, "UNKNOWN", r.Mergeable)
			require.False(t, r.CIGreen)
		})
	}
	for _, s := range []string{"error connecting to api.github.com: dial tcp: i/o timeout", "Could not resolve host: api.github.com"} {
		t.Run("transient_"+s, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, realityArgs, 1, "", " "+s+" ")
			_, e := c.FetchPRReality("o/r", 45, 4)
			class(t, e, "RuntimeError")
			require.EqualError(t, e, "gh pr view failed for o/r#45 (exit 1); treating as transient: "+s)
		})
	}
	t.Run("malformed_json", func(t *testing.T) {
		c, g, _ := client(t)
		expect(g, realityArgs, 0, "<html>500</html>", "")
		_, e := c.FetchPRReality("o/r", 45, 4)
		class(t, e, "RuntimeError")
		require.True(t, strings.HasPrefix(e.Error(), "gh pr view returned unparseable JSON for o/r#45: "))
	})
	t.Run("valid_payload", func(t *testing.T) {
		c, g, _ := client(t)
		data := realityData()
		data.Set("statusCheckRollup", []any{pyjson.O("name", "test", "detailsUrl", jobURL)})
		realityReads(t, g, data, "[[]]", threadPage(t, []any{}, false, nil), 0, rawCheck("pass"), "abc")
		r, e := c.FetchPRReality("o/r", 45, 4)
		require.NoError(t, e)
		require.True(t, r.Exists)
		require.True(t, r.CIGreen)
		require.Equal(t, "45", r.PRNumber)
		require.Equal(t, "feat/12", r.HeadBranch)
		require.Equal(t, "develop", r.BaseBranch)
		require.Equal(t, "abc", r.HeadSHA)
		require.False(t, r.MustFixReviewComments)
	})
	t.Run("empty_rollup_is_not_green", func(t *testing.T) {
		c, g, _ := client(t)
		realityReads(t, g, realityData(), "[[]]", threadPage(t, []any{}, false, nil), 0, "[]", "abc")
		r, e := c.FetchPRReality("o/r", 45, 4)
		require.NoError(t, e)
		require.False(t, r.CIGreen)
		require.Empty(t, r.RequiredChecks)
	})
	t.Run("head_change_after_empty_checks", func(t *testing.T) {
		c, g, _ := client(t)
		realityReads(t, g, realityData(), "[[]]", threadPage(t, []any{}, false, nil), 0, "[]", "def")
		_, e := c.FetchPRReality("o/r", 45, 4)
		class(t, e, "RuntimeError")
		require.EqualError(t, e, "PR #45 head changed while required checks were fetched (abc -> def)")
	})
	for _, raw := range []struct {
		out  string
		code int
	}{{"", 1}, {"<html>500</html>", 0}} {
		t.Run(fmt.Sprint("inline_failure_", raw.code), func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, realityArgs, 0, jsonText(t, realityData()), "")
			expect(g, inlineArgs, raw.code, raw.out, "boom")
			_, e := c.FetchPRReality("o/r", 45, 4)
			class(t, e, "RuntimeError")
		})
	}
}

func TestRealityFields(t *testing.T) {
	// fetch_pr_reality: supported fields, merged/closed state and mergeability.
	for _, tt := range []struct {
		name, state    string
		mergedAt       any
		mergeable      any
		merged, closed bool
		want           string
	}{
		{"merged_state", "MERGED", nil, "MERGEABLE", true, false, "MERGEABLE"},
		{"merged_at", "CLOSED", "2026-01-01", nil, true, true, "UNKNOWN"},
		{"closed_unmerged", "CLOSED", nil, "unknown", false, true, "UNKNOWN"},
		{"open", "OPEN", nil, nil, false, false, "UNKNOWN"},
		{"conflicting", "open", nil, "conflicting", false, false, "CONFLICTING"},
		{"unexpected", "OPEN", nil, "unexpected", false, false, "UNKNOWN"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			data := realityData()
			data.Set("state", tt.state)
			data.Set("mergedAt", tt.mergedAt)
			data.Set("mergeable", tt.mergeable)
			realityReads(t, g, data, "[[]]", threadPage(t, []any{}, false, nil), 0, "[]", "abc")
			r, e := c.FetchPRReality("o/r", 45, 4)
			require.NoError(t, e)
			require.Equal(t, tt.merged, r.Merged)
			require.Equal(t, tt.closed, r.Closed)
			require.Equal(t, tt.want, r.Mergeable)
		})
	}
	for _, tt := range []struct {
		number      any
		want, class string
	}{{true, "1", ""}, {45.9, "45", ""}, {" ٤_٥ ", "45", ""}, {new(big.Int).Lsh(big.NewInt(1), 100), "1267650600228229401496703205376", ""}, {nil, "", "TypeError"}} {
		t.Run("number_"+fmt.Sprint(tt.number), func(t *testing.T) {
			c, g, _ := client(t)
			data := realityData()
			data.Set("number", tt.number)
			realityReads(t, g, data, "[[]]", threadPage(t, []any{}, false, nil), 0, "[]", "abc")
			r, e := c.FetchPRReality("o/r", 45, 4)
			if tt.class != "" {
				class(t, e, tt.class)
			} else {
				require.NoError(t, e)
				require.Equal(t, tt.want, r.PRNumber)
			}
		})
	}
	t.Run("missing_number_key_error_after_reads", func(t *testing.T) {
		c, g, _ := client(t)
		data := pyjson.O("headRefOid", "abc")
		realityReads(t, g, data, "[[]]", threadPage(t, []any{}, false, nil), 0, "[]", "abc")
		_, e := c.FetchPRReality("o/r", 45, 4)
		class(t, e, "KeyError")
		require.EqualError(t, e, "number")
	})
}
func TestRealityCandidatesAndFacts(t *testing.T) {
	for _, threshold := range []int{4, 6} {
		t.Run(fmt.Sprint(threshold), func(t *testing.T) {
			c, g, _ := client(t)
			data := realityData()
			data.Set("comments", []any{pyjson.O("id", "c1", "body", "x [enhancement, importance: 5]")})
			data.Set("latestReviews", []any{pyjson.O("state", "COMMENTED", "author", pyjson.O("login", "gemini-code-assist[bot]")), pyjson.O("state", "PENDING", "author", pyjson.O("login", "draft"))})
			inline := `[[{"id":3409641728,"body":"guard context.mounted","path":"lib/a.dart","line":12,"created_at":"2026-01-15T00:00:00Z","original_commit_id":"bedbec2","commit_id":"later99","user":{"login":"gemini-code-assist[bot]","type":"Bot"}}]]`
			realityReads(t, g, data, inline, threadPage(t, []any{threadNode([]any{3409641728}, true, false)}, false, nil), 0, "[]", "abc")
			r, e := c.FetchPRReality("o/r", 45, threshold)
			require.NoError(t, e)
			require.Equal(t, []string{"gemini-code-assist[bot]"}, r.ReviewedLogins)
			require.Equal(t, threshold == 4, r.MustFixReviewComments)
			if threshold == 4 {
				require.Equal(t, []string{"comment:c1"}, r.MustFixCommentKeys)
				require.Equal(t, "comment:c1", r.ReviewComments[0].CommentID)
				require.Len(t, r.ReviewComments, 2)
			} else {
				require.Empty(t, r.MustFixCommentKeys)
				require.Len(t, r.ReviewComments, 1)
			}
			last := r.ReviewComments[len(r.ReviewComments)-1]
			require.Equal(t, "3409641728", last.CommentID)
			require.Equal(t, "inline", last.Source)
			require.Equal(t, "lib/a.dart", last.Path)
			require.Equal(t, big.NewInt(12), last.Line)
			require.Equal(t, "Bot", last.AuthorType)
			require.Equal(t, "2026-01-15T00:00:00Z", last.CreatedAt)
			require.Equal(t, "bedbec2", last.CommitSHA)
			require.Empty(t, r.ReviewThreadsError)
			require.Len(t, r.ReviewThreads, 1)
			require.True(t, r.ReviewThreads[0].IsResolved)
		})
	}
	t.Run("review_decision_fallback", func(t *testing.T) {
		c, g, _ := client(t)
		data := realityData()
		data.Set("reviewDecision", "CHANGES_REQUESTED")
		realityReads(t, g, data, "[[]]", threadPage(t, []any{}, false, nil), 0, "[]", "abc")
		r, e := c.FetchPRReality("o/r", 45, 4)
		require.NoError(t, e)
		require.Equal(t, []string{"reviewDecision:CHANGES_REQUESTED"}, r.MustFixCommentKeys)
		require.True(t, r.MustFixReviewComments)
		require.Equal(t, "review_decision", r.ReviewComments[0].Source)
	})
}
func TestRealityThreadFailureValue(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		code      int
		want      string
	}{
		{"transport", "", 1, "gh api graphql reviewThreads for o/r#45 failed (exit 1): 502 Bad Gateway"},
		{"graphql_errors", `{"errors":[{"message":"bad query"}]}`, 0, `gh api graphql reviewThreads for o/r#45 returned errors: [{"message": "bad query"}]`},
		{"missing_connection", `{}`, 0, "gh api graphql reviewThreads for o/r#45 returned no reviewThreads"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			realityReads(t, g, realityData(), "[[]]", tt.raw, tt.code, "[]", "abc")
			r, e := c.FetchPRReality("o/r", 45, 4)
			require.NoError(t, e)
			require.True(t, r.Exists)
			require.Empty(t, r.ReviewThreads)
			require.Equal(t, tt.want, r.ReviewThreadsError)
		})
	}
}
func TestRealityRedFallback(t *testing.T) {
	// fetch_pr_reality empty required subset and private repository marker fallback.
	for _, marker := range []bool{false, true} {
		t.Run(fmt.Sprint(marker), func(t *testing.T) {
			c, g, _ := client(t)
			data := realityData()
			data.Set("statusCheckRollup", []any{pyjson.O("name", "test", "detailsUrl", jobURL)})
			expect(g, realityArgs, 0, jsonText(t, data), "")
			expect(g, inlineArgs, 0, "[[]]", "")
			expect(g, threadArgs(""), 0, threadPage(t, []any{}, false, nil), "")
			code, stderr := 0, ""
			if marker {
				code, stderr = 1, "no required checks reported on the branch"
			}
			expect(g, checkArgs(true), code, "[]", stderr)
			expect(g, checkArgs(false), 1, rawCheck("fail"), "")
			expect(g, runArgs, 1, "", "unavailable")
			expect(g, headArgs, 0, `{"headRefOid":"abc"}`, "")
			r, e := c.FetchPRReality("o/r", 45, 4)
			require.NoError(t, e)
			require.False(t, r.CIGreen)
			require.Len(t, r.RequiredChecks, 1)
			require.Equal(t, "fail", r.RequiredChecks[0].Bucket)
		})
	}
}

func TestRealityFailureClasses(t *testing.T) {
	for _, tt := range []struct{ name, raw, want string }{
		{"invalid_utf8", string([]byte{255}), "UnicodeDecodeError"},
		{"integer_limit", strings.Repeat("1", 4301), "ValueError"},
		{"non_object", "[]", "AttributeError"},
	} {
		t.Run("view_"+tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, realityArgs, 0, tt.raw, "")
			_, e := c.FetchPRReality("o/r", 45, 4)
			class(t, e, tt.want)
		})
	}
	for _, kind := range []string{"FileNotFoundError", "UnicodeDecodeError", "ValueError"} {
		t.Run("thread_"+kind, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, realityArgs, 0, jsonText(t, realityData()), "")
			expect(g, inlineArgs, 0, "[[]]", "")
			sentinel := reviewprotocol.NewError(reviewprotocol.Class(kind), "bad")
			g.EXPECT().Run(threadArgs("")).Return(Result{}, sentinel).Once()
			_, e := c.FetchPRReality("o/r", 45, 4)
			require.Same(t, sentinel, e)
		})
	}
	for _, at := range []string{"view", "checks", "head"} {
		t.Run(at, func(t *testing.T) {
			c, g, _ := client(t)
			sentinel := reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "bad")
			if at == "view" {
				g.EXPECT().Run(realityArgs).Return(Result{}, sentinel).Once()
			} else {
				expect(g, realityArgs, 0, jsonText(t, realityData()), "")
				expect(g, inlineArgs, 0, "[[]]", "")
				expect(g, threadArgs(""), 0, threadPage(t, []any{}, false, nil), "")
				if at == "checks" {
					g.EXPECT().Run(checkArgs(true)).Return(Result{}, sentinel).Once()
				} else {
					expect(g, checkArgs(true), 0, "[]", "")
					expect(g, checkArgs(false), 0, "[]", "")
					g.EXPECT().Run(headArgs).Return(Result{}, sentinel).Once()
				}
			}
			_, e := c.FetchPRReality("o/r", 45, 4)
			require.Same(t, sentinel, e)
		})
	}
}
func TestRealityCIBuckets(t *testing.T) {
	for _, bucket := range []string{"pass", "skipping", "pending", "fail", "cancel"} {
		t.Run(bucket, func(t *testing.T) {
			c, g, _ := client(t)
			data := realityData()
			data.Set("statusCheckRollup", []any{pyjson.O("name", "test", "detailsUrl", jobURL)})
			expect(g, realityArgs, 0, jsonText(t, data), "")
			expect(g, inlineArgs, 0, "[[]]", "")
			expect(g, threadArgs(""), 0, threadPage(t, []any{}, false, nil), "")
			expect(g, checkArgs(true), 0, rawCheck(bucket), "")
			if bucket == "fail" || bucket == "cancel" {
				expect(g, runArgs, 1, "", "unavailable")
			}
			expect(g, headArgs, 0, `{"headRefOid":"abc"}`, "")
			r, e := c.FetchPRReality("o/r", 45, 4)
			require.NoError(t, e)
			require.Equal(t, bucket == "pass" || bucket == "skipping", r.CIGreen)
		})
	}
}
func TestThreadMalformedContainers(t *testing.T) {
	for _, value := range []any{nil, false, "", []any{}, pyjson.O()} {
		t.Run(fmt.Sprintf("falsy_%T", value), func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, threadArgs(""), 0, jsonText(t, pyjson.O("data", value)), "")
			_, e := c.FetchReviewThreads("o/r", 45)
			require.EqualError(t, e, "gh api graphql reviewThreads for o/r#45 returned no reviewThreads")
		})
	}
	t.Run("truthy_non_object", func(t *testing.T) {
		c, g, _ := client(t)
		expect(g, threadArgs(""), 0, `{"data":[1]}`, "")
		_, e := c.FetchReviewThreads("o/r", 45)
		class(t, e, "AttributeError")
	})
	t.Run("non_list_comment_nodes", func(t *testing.T) {
		c, g, _ := client(t)
		n := threadNode(nil, false, false)
		n.Set("comments", connection(nil, false, nil))
		n.Get("comments").(*pyjson.Object).Set("nodes", pyjson.O())
		expect(g, threadArgs(""), 0, threadPage(t, []any{n}, false, nil), "")
		got, e := c.FetchReviewThreads("o/r", 45)
		require.NoError(t, e)
		require.Empty(t, got[0].CommentIDs)
	})
	t.Run("missing_id_and_comments", func(t *testing.T) {
		c, g, _ := client(t)
		expect(g, threadArgs(""), 0, threadPage(t, []any{pyjson.O()}, false, nil), "")
		_, e := c.FetchReviewThreads("o/r", 45)
		require.EqualError(t, e, "gh api graphql thread (no id) comments for o/r#45 returned no pageInfo")
	})
	t.Run("falsy_errors_is_success", func(t *testing.T) {
		c, g, _ := client(t)
		raw := threadPage(t, []any{}, false, nil)
		raw = strings.Replace(raw, `{"data":`, `{"errors":[],"data":`, 1)
		expect(g, threadArgs(""), 0, raw, "")
		got, e := c.FetchReviewThreads("o/r", 45)
		require.NoError(t, e)
		require.Empty(t, got)
	})
}
