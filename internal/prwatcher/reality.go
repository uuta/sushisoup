package prwatcher

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/prwatcher/internal/prdata"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/pyint"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

// REVIEW_THREADS_GRAPHQL_QUERY from app/pr_watcher.py, including leading/trailing newlines.
const ReviewThreadsGraphQLQuery = `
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

// REVIEW_THREAD_COMMENTS_GRAPHQL_QUERY from app/pr_watcher.py, including leading/trailing newlines.
const ReviewThreadCommentsGraphQLQuery = `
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

const reviewThreadsMaxPages = 20
const PRViewJSONFields = "number,headRefName,state,mergedAt,createdAt,statusCheckRollup,reviewDecision,comments,latestReviews,mergeable,headRefOid,baseRefName,mergeCommit,mergedBy"

type (
	PRReality     = prdata.PRReality
	ReviewComment = prdata.ReviewComment
	ReviewThread  = prdata.ReviewThread
	RequiredCheck = prdata.RequiredCheck
)

func nextCursor(info any, what string) (string, error) {
	o, ok := info.(*pyjson.Object)
	if !ok {
		return "", runtimeError("%s returned no pageInfo", what)
	}
	if !pyjson.Truthy(o.Get("hasNextPage")) {
		return "", nil
	}
	cursor, ok := o.Get("endCursor").(string)
	if !ok || cursor == "" {
		return "", runtimeError("%s reports hasNextPage but returned no usable endCursor; refusing to treat a partial result as complete", what)
	}
	return cursor, nil
}
func commentIDsFromNodes(v any) []*big.Int {
	out := []*big.Int{}
	nodes, _ := v.([]any)
	for _, v := range nodes {
		if o, ok := v.(*pyjson.Object); ok {
			if id, ok := o.Get("databaseId").(*big.Int); ok {
				out = append(out, id)
			}
		}
	}
	return out
}
func raiseOnGraphQLErrors(data any, what string) error {
	o, ok := data.(*pyjson.Object)
	if ok && !pyjson.Truthy(o.Get("errors")) {
		return nil
	}
	errors := data
	if ok {
		errors = o.Get("errors")
	}
	encoded, e := pyjson.EncodeEvidence(errors, pyjson.ASCII)
	if e != nil {
		return e
	}
	// ASCII json.dumps output: byte and code point boundaries are identical.
	if len(encoded) > 400 {
		encoded = encoded[:400]
	}
	return runtimeError("%s returned errors: %s", what, encoded)
}

// jsonGetPath follows Python .get calls, including `(value or {}).get` at
// intermediate nodes. Truthy malformed containers still raise AttributeError.
func jsonGetPath(v any, keys ...string) (any, error) {
	for _, key := range keys {
		if !pyjson.Truthy(v) {
			v = pyjson.O()
		}
		o, ok := v.(*pyjson.Object)
		if !ok {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassAttributeError, fmt.Sprintf("%s object has no attribute get", pythonType(v)))
		}
		v = o.Get(key)
	}
	return v, nil
}
func (c *Client) fetchThreadCommentIDs(id string, first *pyjson.Object, what string) ([]*big.Int, error) {
	ids := commentIDsFromNodes(first.Get("nodes"))
	cursor, e := nextCursor(first.Get("pageInfo"), what)
	if e != nil {
		return nil, e
	}
	// Python counts follow-up pages here: the initial comments page was embedded
	// in reviewThreads, so at most 20 additional calls (21 pages total).
	for pages := 1; cursor != ""; pages++ {
		if pages > reviewThreadsMaxPages {
			return nil, runtimeError("%s exceeded 20 comment pages; refusing to page further", what)
		}
		data, e := c.APIJSON([]string{"gh", "api", "graphql", "-f", "query=" + ReviewThreadCommentsGraphQLQuery, "-f", "id=" + id, "-f", "cursor=" + cursor}, what)
		if e != nil {
			return nil, e
		}
		if e = raiseOnGraphQLErrors(data, what); e != nil {
			return nil, e
		}
		v, e := jsonGetPath(data, "data", "node", "comments")
		if e != nil {
			return nil, e
		}
		comments, ok := v.(*pyjson.Object)
		if !ok {
			return nil, runtimeError("%s returned no comments connection", what)
		}
		ids = append(ids, commentIDsFromNodes(comments.Get("nodes"))...)
		cursor, e = nextCursor(comments.Get("pageInfo"), what)
		if e != nil {
			return nil, e
		}
	}
	return ids, nil
}
func (c *Client) threadFromNode(node *pyjson.Object, repo string, pr int) (ReviewThread, error) {
	id := text(node.Get("id"))
	comments, ok := node.Get("comments").(*pyjson.Object)
	if !ok {
		comments = pyjson.O()
	}
	shown := id
	if shown == "" {
		shown = "(no id)"
	}
	what := fmt.Sprintf("gh api graphql thread %s comments for %s#%d", shown, repo, pr)
	ids, e := c.fetchThreadCommentIDs(id, comments, what)
	if e != nil {
		return ReviewThread{}, e
	}
	return ReviewThread{ThreadID: id, IsResolved: pyjson.Truthy(node.Get("isResolved")), IsOutdated: pyjson.Truthy(node.Get("isOutdated")), CommentIDs: ids}, nil
}
func (c *Client) FetchReviewThreads(repo string, pr int) ([]ReviewThread, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return nil, runtimeError("repository %s is not in owner/name form", pyjson.Repr(repo))
	}
	what := fmt.Sprintf("gh api graphql reviewThreads for %s#%d", repo, pr)
	threads := []ReviewThread{}
	cursor := ""
	for range reviewThreadsMaxPages {
		args := []string{"gh", "api", "graphql", "-f", "query=" + ReviewThreadsGraphQLQuery, "-f", "owner=" + owner, "-f", "name=" + name, "-F", "pr=" + strconv.Itoa(pr)}
		if cursor != "" {
			args = append(args, "-f", "cursor="+cursor)
		}
		data, e := c.APIJSON(args, what)
		if e != nil {
			return nil, e
		}
		if e = raiseOnGraphQLErrors(data, what); e != nil {
			return nil, e
		}
		v, e := jsonGetPath(data, "data", "repository", "pullRequest", "reviewThreads")
		if e != nil {
			return nil, e
		}
		connection, ok := v.(*pyjson.Object)
		if !ok {
			return nil, runtimeError("%s returned no reviewThreads", what)
		}
		nodes, ok := connection.Get("nodes").([]any)
		if !ok {
			return nil, runtimeError("%s returned malformed reviewThreads nodes", what)
		}
		for _, v := range nodes {
			if node, ok := v.(*pyjson.Object); ok {
				thread, e := c.threadFromNode(node, repo, pr)
				if e != nil {
					return nil, e
				}
				threads = append(threads, thread)
			}
		}
		cursor, e = nextCursor(connection.Get("pageInfo"), what)
		if e != nil {
			return nil, e
		}
		if cursor == "" {
			return threads, nil
		}
	}
	return nil, runtimeError("%s exceeded 20 pages; refusing to page further", what)
}

func missingPRReality(pr int) PRReality {
	return PRReality{PRNumber: strconv.Itoa(pr), Mergeable: "UNKNOWN"}
}
func (c *Client) FetchPRReality(repo string, pr, threshold int) (PRReality, error) {
	var reality PRReality
	r, e := c.GitHub.Run([]string{"gh", "pr", "view", strconv.Itoa(pr), "--repo", repo, "--json", PRViewJSONFields})
	if e != nil {
		return reality, e
	}
	if r.Code != 0 {
		stderr := pytext.Lower(r.Err)
		for _, marker := range []string{"not found", "could not resolve to", "404"} {
			if strings.Contains(stderr, marker) {
				return missingPRReality(pr), nil
			}
		}
		return reality, runtimeError("gh pr view failed for %s#%d (exit %d); treating as transient: %s", repo, pr, r.Code, pytext.Strip(r.Err))
	}
	// Unlike APIJSON, json.loads(res.stdout) has no empty-string fallback.
	v, e := decode(r.Out, "")
	if reviewprotocol.IsClass(e, reviewprotocol.ClassJSONDecodeError) {
		return reality, runtimeError("gh pr view returned unparseable JSON for %s#%d: %s", repo, pr, e)
	}
	if e != nil {
		return reality, e
	}
	data, ok := v.(*pyjson.Object)
	if !ok {
		return reality, reviewprotocol.NewError(reviewprotocol.ClassAttributeError, fmt.Sprintf("%s object has no attribute get", pythonType(v)))
	}
	state := upper(text(data.Get("state")))
	merged := state == "MERGED" || pyjson.Truthy(data.Get("mergedAt"))
	keys := ExtractMustFixReviewCommentKeys(data, threshold)
	if len(keys) == 0 && pyjson.Equal(data.Get("reviewDecision"), "CHANGES_REQUESTED") {
		keys = []string{"reviewDecision:CHANGES_REQUESTED"}
	}
	comments := TopLevelReviewComments(data, threshold)
	inline, e := c.FetchReviewComments(repo, pr)
	if e != nil {
		return reality, e
	}
	comments = append(comments, inline...)
	mergeable := upper(text(data.Get("mergeable")))
	if mergeable != "MERGEABLE" && mergeable != "CONFLICTING" && mergeable != "UNKNOWN" {
		mergeable = "UNKNOWN"
	}
	threads, e := c.FetchReviewThreads(repo, pr)
	threadError := ""
	if reviewprotocol.IsClass(e, reviewprotocol.ClassRuntimeError) {
		threads = []ReviewThread{}
		threadError = e.Error()
	} else if e != nil {
		return reality, e
	}
	head := text(data.Get("headRefOid"))
	rollup, present := data.Lookup("statusCheckRollup")
	entries, array := rollup.([]any)
	hasChecks := len(entries) > 0
	created, _ := parseTimestamp(data.Get("createdAt"))
	checks, checksVerified, e := c.fetchRequiredChecks(repo, pr, rollup, head)
	if e != nil {
		return reality, e
	}
	current, e := c.FetchPRHeadSHA(repo, pr)
	if e != nil {
		return reality, e
	}
	if current != head {
		before, after := head, current
		if before == "" {
			before = "(missing)"
		}
		if after == "" {
			after = "(missing)"
		}
		return reality, runtimeError("PR #%d head changed while required checks were fetched (%s -> %s)", pr, before, after)
	}
	number, ok := data.Lookup("number")
	if !ok {
		return reality, reviewprotocol.NewError(reviewprotocol.ClassKeyError, "number")
	}
	id, e := pyint.String(number)
	if e != nil {
		return reality, e
	}
	green := len(checks) > 0
	for _, check := range checks {
		if check.Bucket != "pass" && check.Bucket != "skipping" {
			green = false
		}
	}
	return PRReality{
		MergeFacts: &store.MergeObservation{MergedAt: text(data.Get("mergedAt")), MergeCommitSHA: text(objectOrEmpty(data.Get("mergeCommit")).Get("oid")),
			MergedBy: jsonString(objectOrEmpty(data.Get("mergedBy")).Get("login")), HeadSHA: head, BaseBranch: text(data.Get("baseRefName")), PRNumber: integerIdentity(id)},
		Exists: true, PRNumber: id, HeadBranch: text(data.Get("headRefName")),
		CreatedAt: created, RollupKnown: present && array && checksVerified && hasChecks == (len(checks) > 0), RollupHasChecks: hasChecks,
		Merged: merged, Closed: state == "CLOSED", CIGreen: green,
		MustFixReviewComments: len(keys) > 0, MustFixCommentKeys: keys,
		ReviewComments: comments, ReviewedLogins: CompletedReviewerLogins(data),
		Mergeable: mergeable, HeadSHA: head, BaseBranch: text(data.Get("baseRefName")),
		ReviewThreads: threads, ReviewThreadsError: threadError, RequiredChecks: checks,
	}, nil
}
