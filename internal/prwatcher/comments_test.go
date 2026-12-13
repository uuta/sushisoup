package prwatcher

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

// Comment classification, including
// all Issue #216 rows and both directions of each Unicode regex boundary.
func TestCommentClassifierTable(t *testing.T) {
	for _, tt := range []struct {
		body, verdict string
		candidate     bool
		importance    int
	}{
		{"add a unit test", "needs_pm_validation", false, -1},
		{"This must be addressed before merge", "needs_pm_validation", true, -1},
		{"This is a nit ", "valid_optional", false, -1},
		{"NİT: rename", "needs_pm_validation", false, -1},
		{"[possİble bug", "needs_pm_validation", true, -1},
		{"importance: 9", "needs_pm_validation", true, 9},
		{"İmportance: 9", "needs_pm_validation", true, 9},
		{"importance: ٥", "needs_pm_validation", true, 5},
		{"[possible bugé", "needs_pm_validation", false, -1},
		{"[possible bug_", "needs_pm_validation", false, -1},
		{"[possible bug²", "needs_pm_validation", false, -1},
		{"[possible bug😀", "needs_pm_validation", true, -1},
		{"[possible iſſue", "needs_pm_validation", true, -1},
		{"[ſecurity", "needs_pm_validation", true, -1},
		{"[ securıty", "needs_pm_validation", true, -1},
		{"[\u001cpossible bug", "needs_pm_validation", true, -1},
		{"éimportance: 9", "needs_pm_validation", false, -1},
		{"_importance: 9", "needs_pm_validation", false, -1},
		{"😀importance: 9", "needs_pm_validation", true, 9},
		{"importance: 12345", "needs_pm_validation", false, -1},
		{"importance: 4é", "needs_pm_validation", false, -1},
		{"importance: 4_", "needs_pm_validation", false, -1},
		{"importance: 4²", "needs_pm_validation", false, -1},
		{"importance: 4😀", "needs_pm_validation", true, 4},
		{"importance: 0004", "needs_pm_validation", true, 4},
		{"importance: 2 ... importance: 8", "needs_pm_validation", true, 8},
		{"importance: 5", "needs_pm_validation", true, 5},
		{"Importance:7", "needs_pm_validation", true, 7},
		{"no importance marker here", "needs_pm_validation", false, -1},
		{"", "valid_optional", false, -1},
		{"must-fix: handle missing state", "needs_pm_validation", true, -1},
		{"this is blocking", "needs_pm_validation", true, -1},
		{"these are blockers", "needs_pm_validation", true, -1},
		{"we must fix these issues", "needs_pm_validation", true, -1},
		{"these are must fixes", "needs_pm_validation", true, -1},
		{"address this before merges", "needs_pm_validation", true, -1},
		{"changes requested", "needs_pm_validation", true, -1},
		{"just a thought", "needs_pm_validation", false, -1},
		{"please rename this variable to be clearer", "needs_pm_validation", false, -1},
		{"consider extracting this block into a helper", "needs_pm_validation", false, -1},
		{"this loop reallocates on every iteration", "needs_pm_validation", false, -1},
		{"![high priority](badge.svg) `ref.read` after `await` should be guarded with `context.mounted`.", "needs_pm_validation", false, -1},
		{"nit: rename this", "valid_optional", false, -1},
		{"already addressed", "needs_pm_validation", false, -1},
		{"optional: tidy up later", "valid_optional", false, -1},
		{"non-blocking suggestion", "valid_optional", false, -1},
		{"guard context.mounted here", "needs_pm_validation", false, -1},
		{"This blocking bug should be resolved", "needs_pm_validation", true, -1},
		{"blocking bug should be resolved", "needs_pm_validation", true, -1},
		{"has been addressed", "needs_pm_validation", false, -1},
		{"resolved already", "needs_pm_validation", false, -1},
		{"this was resolved in a prior commit", "needs_pm_validation", false, -1},
		{"outdated", "needs_pm_validation", false, -1},
		{"wontfix", "needs_pm_validation", false, -1},
		{"this is blocking but already addressed", "needs_pm_validation", true, -1},
		{"**Suggestion:** consider caching [performance, importance: 5]", "needs_pm_validation", true, 5},
		{"validates value.strip() but returns the unstripped value [possible bug, importance: 5]", "needs_pm_validation", true, 5},
		{"[possible issue, minor] this could race", "needs_pm_validation", true, -1},
		{"[security, high] shell injection via unquoted path", "needs_pm_validation", true, -1},
		{"[Possible Bug]", "needs_pm_validation", true, -1},
		{"optional: worth a look [possible bug, importance: 9]", "valid_optional", false, 9},
		{"nit: naming [security, importance: 10]", "valid_optional", false, 10},
		{"non-blocking [possible issue, importance: 8]", "valid_optional", false, 8},
		{"**Suggestion:** tidy this up [style, importance: 3]", "needs_pm_validation", false, 3},
		{"**Suggestion:** guard the None case [style, importance: 4]", "needs_pm_validation", true, 4},
		{"**Suggestion:** strip before storing [enhancement, importance: 5]", "needs_pm_validation", true, 5},
		{"**Suggestion:** rename for clarity [style, importance: 2]", "needs_pm_validation", false, 2},
		{"x [possible bug, importance: 5]", "needs_pm_validation", true, 5},
		{"PR Reviewer Guide", "needs_pm_validation", false, -1},
		{"y [enhancement, importance: 5]", "needs_pm_validation", true, 5},
		{"x [enhancement, importance: 5]", "needs_pm_validation", true, 5},
	} {
		t.Run(tt.body, func(t *testing.T) {
			require.Equal(t, tt.verdict, DefaultValidateComment(ReviewComment{Body: tt.body}))
			require.Equal(t, tt.candidate, BodyIsValidationCandidate(tt.body, 4))
			value := ImportanceValue(tt.body)
			if tt.importance < 0 {
				require.Nil(t, value)
			} else {
				require.NotNil(t, value)
				require.Equal(t, tt.importance, *value)
			}
		})
	}
}

// Exercise verdicts both with and without an independent must-fix signal.
func TestIncidentalWords(t *testing.T) {
	for _, tt := range []struct {
		body, verdict              string
		candidate, signalCandidate bool
	}{
		{"add a unit test for this", "needs_pm_validation", false, true},
		{"nit: rename x", "valid_optional", false, false},
		{"nit rename x", "valid_optional", false, true},
		{"this returns stale data", "needs_pm_validation", false, true},
		{"the rejected path leaks the lease", "needs_pm_validation", false, true},
		{"outdated cache entry is served", "needs_pm_validation", false, true},
		{"optional: consider caching", "valid_optional", false, false},
		{"non-blocking: consider caching", "valid_optional", false, false},
		{"nonblocking: consider caching", "valid_optional", false, false},
		{"nit：", "valid_optional", false, true},
		{"日本nit", "needs_pm_validation", false, true},
		{"nit日本", "needs_pm_validation", false, true},
		{"日本nit: rename x", "needs_pm_validation", false, true},
		{"nit:日本", "valid_optional", false, false},
		{"😀nit😀", "valid_optional", false, true},
		{"optionally consider caching", "needs_pm_validation", false, true},
		{"non-blockingly", "needs_pm_validation", true, true},
	} {
		t.Run(tt.body, func(t *testing.T) {
			require.Equal(t, tt.verdict, DefaultValidateComment(ReviewComment{Body: tt.body}))
			require.Equal(t, tt.candidate, BodyIsValidationCandidate(tt.body, 4))
			body := "must-fix: " + tt.body
			require.Equal(t, tt.verdict, DefaultValidateComment(ReviewComment{Body: body}))
			require.Equal(t, tt.signalCandidate, BodyIsValidationCandidate(body, 4))
		})
	}
}

func TestMarkerBoundaries(t *testing.T) {
	for _, markers := range [][]string{nonMustFixMarkers, optionalMarkers} {
		for _, marker := range markers {
			t.Run(marker, func(t *testing.T) {
				only := []string{marker}
				require.True(t, containsWholeWordMarker(marker, only))
				require.True(t, containsWholeWordMarker("("+marker+")", only))
				require.True(t, containsWholeWordMarker("😀"+marker+"：", only))
				for _, neighbor := range []string{"a", "9", "_", "日本", "é", "²"} {
					require.False(t, containsWholeWordMarker(neighbor+marker, only))
					require.Equal(t, marker == "nit:", containsWholeWordMarker(marker+neighbor, only))
					// A rejected occurrence must not hide a later whole-word match.
					require.True(t, containsWholeWordMarker(neighbor+marker+" "+marker, only))
				}
			})
		}
	}
}

func TestSignalMarkerSubstrings(t *testing.T) {
	for _, markers := range [][]string{mustFixMarkers, forwardActionMarkers} {
		for _, marker := range markers {
			t.Run(marker, func(t *testing.T) {
				for _, body := range []string{marker, "x" + marker, marker + "s", "日本" + marker + "日本"} {
					require.True(t, containsMarker(body, []string{marker}))
					require.True(t, BodyIsValidationCandidate(body, 4))
					require.Equal(t, "needs_pm_validation", DefaultValidateComment(ReviewComment{Body: body}))
				}
			})
		}
	}
}

func TestMarkerLists(t *testing.T) {
	require.Equal(t, []string{"must_fix", "must-fix", "must fix", "changes requested", "blocking", "blocker"}, mustFixMarkers)
	require.Equal(t, []string{"optional", "non-blocking", "nonblocking", "nit:"}, nonMustFixMarkers)
	require.Empty(t, invalidMarkers)
	require.Equal(t, []string{"optional", "non-blocking", "nonblocking", "nit:", "nit"}, optionalMarkers)
	require.Equal(t, []string{"must be addressed", "should be addressed", "needs to be addressed", "must be resolved", "should be resolved", "needs to be resolved", "must be fixed", "should be fixed", "needs to be fixed", "before merge", "before merging"}, forwardActionMarkers)
}

func TestValidationStateAndThreshold(t *testing.T) {
	for _, marker := range []string{"already addressed", "addressed already", "has been addressed", "have been addressed", "was addressed", "were addressed", "already resolved", "resolved already", "has been resolved", "have been resolved", "was resolved", "were resolved", "outdated", "wontfix", "won't fix", "stale", "rejected"} {
		body := "blocking [possible bug, importance: 9] " + marker
		require.True(t, BodyIsValidationCandidate(body, 4))
		require.Equal(t, "needs_pm_validation", DefaultValidateComment(ReviewComment{Body: body}))
		require.False(t, BodyIsValidationCandidate(marker, 4))
		require.Equal(t, "needs_pm_validation", DefaultValidateComment(ReviewComment{Body: marker}))
		require.Equal(t, "valid_optional", DefaultValidateComment(ReviewComment{Body: "optional: " + marker}))
	}
	for _, marker := range forwardActionMarkers {
		require.True(t, BodyIsValidationCandidate(marker, 4))
		require.Equal(t, "needs_pm_validation", DefaultValidateComment(ReviewComment{Body: marker}))
	}
	require.Equal(t, "valid_optional", DefaultValidateComment(ReviewComment{Body: "\u001c\u00a0\n"}))
	for _, body := range []string{"", "optional", "already addressed", "must-fix"} {
		require.Equal(t, "needs_pm_validation", DefaultValidateComment(ReviewComment{Body: body, State: "changes_requested"}))
	}
	require.Equal(t, "valid_optional", DefaultValidateComment(ReviewComment{State: "APPROVED"}))
	require.False(t, BodyIsValidationCandidate("importance: 5", 6))
	require.True(t, BodyIsValidationCandidate("importance: 5", 5))
}

func TestCommentCollection(t *testing.T) {
	data := pyjson.O("comments", []any{nil, pyjson.O("id", "c1", "body", "optional cleanup"), pyjson.O("id", "c2", "body", "must-fix: handle missing state"), pyjson.O("body", "This must be addressed before merge", "author", pyjson.O("login", "bot[bot]"))}, "latestReviews", []any{pyjson.O("id", "r1", "state", "COMMENTED", "body", "already addressed"), pyjson.O("id", "r2", "state", "changes_requested", "body", "fix this")}, "reviews", []any{pyjson.O("state", "CHANGES_REQUESTED")}, "reviewDecision", "CHANGES_REQUESTED")
	require.Equal(t, []string{"comment:c2", "comment:index-3", "latest_review:r2"}, ExtractMustFixReviewCommentKeys(data, 4))
	cs := TopLevelReviewComments(data, 4)
	require.Len(t, cs, 3)
	require.Equal(t, ReviewComment{CommentID: "comment:index-3", Body: "This must be addressed before merge", Source: "comment", Author: "bot[bot]", AuthorType: "Bot"}, cs[1])
	require.Equal(t, "latest_review", cs[2].Source)
	forwardReview := TopLevelReviewComments(pyjson.O("latestReviews", []any{pyjson.O("body", "blocking bug should be resolved", "state", "COMMENTED")}), 4)
	require.Len(t, forwardReview, 1)
	require.Equal(t, "latest_review", forwardReview[0].Source)
	require.Equal(t, "needs_pm_validation", DefaultValidateComment(forwardReview[0]))
	for _, c := range cs {
		require.Equal(t, "needs_pm_validation", DefaultValidateComment(c))
	}
	data.Set("latestReviews", []any{pyjson.O("state", "APPROVED", "body", "lgtm")})
	require.Equal(t, ReviewComment{CommentID: "reviewDecision:CHANGES_REQUESTED", Source: "review_decision", State: "CHANGES_REQUESTED"}, TopLevelReviewComments(data, 4)[2])
	data.Set("comments", nil)
	data.Set("reviewDecision", nil)
	require.Empty(t, TopLevelReviewComments(data, 4))
	require.Empty(t, ExtractMustFixReviewCommentKeys(data, 4))
	for _, field := range []string{"comments", "latestReviews"} {
		data.Set(field, "bad")
	}
	require.Empty(t, TopLevelReviewComments(data, 4))
	require.Empty(t, ExtractMustFixReviewCommentKeys(data, 4))
	botData := pyjson.O("comments", []any{pyjson.O("id", "c1", "body", "PR Reviewer Guide"), pyjson.O("id", "c2", "body", "x [possible bug, importance: 5]")}, "latestReviews", []any{pyjson.O("id", "r1", "state", "COMMENTED", "body", "y [enhancement, importance: 5]")})
	require.Equal(t, []string{"comment:c2", "latest_review:r1"}, ExtractMustFixReviewCommentKeys(botData, 4))
	require.Equal(t, []string{"comment:c2"}, ExtractMustFixReviewCommentKeys(botData, 6))
	require.Len(t, TopLevelReviewComments(botData, 6), 1)
}

func TestCommentIdentity(t *testing.T) {
	for _, tt := range []struct{ id, want string }{{" +١_٢ ", "12"}, {"1.5", "-6977868918970154729"}, {"True", "4376522228412396763"}, {"999999999999999999999999", "999999999999999999999999"}} {
		t.Run(tt.id, func(t *testing.T) {
			id, e := (ReviewComment{CommentID: tt.id}).GitHubCommentID()
			require.NoError(t, e)
			require.Equal(t, tt.want, id.String())
		})
	}
	c := ReviewComment{CommentID: "123", Body: "hello"}
	require.Equal(t, "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824", c.BodyHash())
	key, e := c.StableKey()
	require.NoError(t, e)
	require.Equal(t, "123:2cf24dba5fb0", key)
	require.Equal(t, "x:True", commentKey("x", pyjson.O("id", true), 0))
	require.Equal(t, "x:7.0", commentKey("x", pyjson.O("id", float64(7)), 0))
	require.Equal(t, "x:2", commentKey("x", pyjson.O("id", false, "databaseId", big.NewInt(2)), 0))
	require.Equal(t, "x:url", commentKey("x", pyjson.O("url", "url"), 0))
	require.Equal(t, "x:index-4", commentKey("x", pyjson.O("id", big.NewInt(0)), 4))
	for source, want := range map[string]string{"inline": "inline_review", "comment": "top_level", "latest_review": "review_body", "review_decision": "unknown", "other": "unknown"} {
		require.Equal(t, want, DBSource(source))
	}
	require.Equal(t, "i̇bot", NormalizeLogin(" İBOT[BoT] "))
}

func TestCompletedReviewerLogins(t *testing.T) {
	data := pyjson.O("latestReviews", []any{nil, pyjson.O("state", "COMMENTED", "author", pyjson.O("login", "gemini-code-assist[bot]")), pyjson.O("state", "approved", "author", pyjson.O("login", "octocat")), pyjson.O("state", "CHANGES_REQUESTED", "user", pyjson.O("login", "reviewer3")), pyjson.O("state", "APPROVED", "author", pyjson.O("login", "octocat")), pyjson.O("state", "APPROVED"), pyjson.O("state", "PENDING", "author", pyjson.O("login", "draft")), pyjson.O("state", "DISMISSED", "author", pyjson.O("login", "withdrawn"))})
	require.Equal(t, []string{"gemini-code-assist[bot]", "octocat", "reviewer3"}, CompletedReviewerLogins(data))
	require.Empty(t, CompletedReviewerLogins(pyjson.O("latestReviews", nil)))
	require.Empty(t, CompletedReviewerLogins(pyjson.O()))
	login, typ := authorLoginType(pyjson.O("user", pyjson.O(), "author", pyjson.O("login", "ignored")))
	require.Empty(t, login)
	require.Empty(t, typ)
	login, typ = authorLoginType(pyjson.O("user", false, "author", pyjson.O("login", "x[bot]", "type", "User")))
	require.Equal(t, "x[bot]", login)
	require.Equal(t, "User", typ)
}

// fetch_review_comments: exact argv and _gh_api_pages / page error prefixes.
func TestInlineReviewCommentCollection(t *testing.T) {
	args := []string{"gh", "api", "--paginate", "--slurp", "repos/o/r/pulls/45/comments?per_page=100"}
	for _, tt := range []struct {
		name, out, stderr, message string
		code                       int
	}{
		{name: "non_list", out: `{}`, message: "gh api inline review comments for o/r#45 returned dict, expected --slurp\u0027s outer array of pages"},
		{name: "malformed_page", out: `[[{"id":1}],{}]`, message: "gh api inline review comments for o/r#45 returned a dict page, expected a list of inline review comments"},
		{name: "failure", code: 1, stderr: " boom \n", message: "gh api inline review comments for o/r#45 failed (exit 1): boom"},
		{name: "malformed_json", out: `<html>`, message: "gh api inline review comments for o/r#45 returned unparseable JSON:"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, args, tt.code, tt.out, tt.stderr)
			cs, e := c.FetchReviewComments("o/r", 45)
			require.Nil(t, cs)
			class(t, e, "RuntimeError")
			if tt.name == "malformed_json" {
				require.ErrorContains(t, e, tt.message)
			} else {
				require.EqualError(t, e, tt.message)
			}
		})
	}
	c, g, _ := client(t)
	expect(g, args, 0, `[[null,{}, {"id":null},{"id":0,"body":false,"line":0,"original_line":8,"path":"a.go","user":{"login":"b[bot]"},"created_at":"date","original_commit_id":"old","commit_id":"new","in_reply_to_id":2}],[{"id":true,"body":7,"line":null,"original_line":9,"author":{"login":"a"},"commit_id":"new","in_reply_to_id":true},{"id":2,"in_reply_to_id":2.0}]]`, "")
	cs, e := c.FetchReviewComments("o/r", 45)
	require.NoError(t, e)
	require.Len(t, cs, 3)
	require.Equal(t, ReviewComment{CommentID: "0", Source: "inline", Path: "a.go", Line: big.NewInt(0), Author: "b[bot]", AuthorType: "Bot", CreatedAt: "date", CommitSHA: "old", InReplyToID: big.NewInt(2)}, cs[0])
	require.Equal(t, "True", cs[1].CommentID)
	require.Equal(t, "7", cs[1].Body)
	require.Equal(t, big.NewInt(9), cs[1].Line)
	require.Equal(t, "new", cs[1].CommitSHA)
	require.Nil(t, cs[1].InReplyToID)
	require.Nil(t, cs[2].InReplyToID)
}
