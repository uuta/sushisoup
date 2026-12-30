package resolution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/prdata"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/pyint"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

type Store interface {
	ResolveRun(context.Context, string, string, int) (store.LauncherRun, error)
	GetReviewComment(string, string) (*store.ReviewComment, error)
	RecordReviewCommentResolution(string, string, store.ReviewCommentResolution) (*store.ReviewComment, error)
	Close()
}
type CommitVerifier interface {
	VerifyAddressedCommit(string, int, string, string, string) (string, error)
}
type RealityFetcher interface {
	FetchPRReality(string, int, int) (prdata.PRReality, error)
}
type ActorFetcher interface{ FetchAuthenticatedGitHubLogin() (string, error) }

// GitHub supplies the three read capabilities used by the CLI.
type GitHub interface {
	CommitVerifier
	RealityFetcher
	ActorFetcher
}

type ResolutionDependencies struct {
	setup    func() (ResolutionDependencies, bool)
	Open     func() (Store, error)
	Verifier CommitVerifier
	Reality  RealityFetcher
	Actor    ActorFetcher
}

func Command(args []string, load runtimeenv.Loader, newGitHub func(runtimeenv.Environment, io.Writer) GitHub, out, errout io.Writer) int {
	configure := runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) ResolutionDependencies {
		client := newGitHub(env, errout)
		return ResolutionDependencies{Open: func() (Store, error) {
			return store.OpenWithLookup(context.Background(), env.Get)
		}, Verifier: client, Reality: client, Actor: client}
	})
	return RunResolution(args, ResolutionDependencies{setup: configure}, out, errout)
}

const resolutionUsage = "usage: sushisoup record-review-comment-resolution (--run ID | --repo REPO --issue ISSUE) --comment-key KEY --resolution-status STATUS [--pm-decision DECISION] [--commit-sha SHA] [--verification-summary SUMMARY] [--verification-ref REF] [--user-question QUESTION] [--github-reply-id ID]"

func parseResolution(args []string) (map[string]any, []any, bool, error) {
	v := map[string]any{}
	var refs []any
	allowed := []string{"run", "repo", "issue", "comment-key", "resolution-status", "pm-decision", "commit-sha", "verification-summary", "verification-ref", "user-question", "github-reply-id"}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--help" || a == "-h" {
			return v, refs, true, nil
		}
		key, value, equal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		matches := []string{}
		for _, k := range allowed {
			if k == key {
				matches = []string{k}
				break
			}
			if strings.HasPrefix(k, key) {
				matches = append(matches, k)
			}
		}
		if !strings.HasPrefix(a, "--") || len(matches) != 1 {
			return nil, nil, false, fmt.Errorf("unrecognized argument %s", a)
		}
		key = matches[0]
		if !equal {
			i++
			if i == len(args) || !resolutionValueToken(args[i]) {
				return nil, nil, false, fmt.Errorf("--%s: expected one argument", key)
			}
			value = args[i]
		}
		var parsed any = value
		if key == "issue" || key == "github-reply-id" {
			// int() rejects these four str.strip() whitespace characters.
			if strings.ContainsAny(value, "\x1c\x1d\x1e\x1f") {
				return nil, nil, false, reviewprotocol.NewError(reviewprotocol.ClassValueError, "invalid literal for int()")
			}
			n, e := pyint.String(value)
			if e != nil {
				return nil, nil, false, e
			}
			parsed, _ = new(big.Int).SetString(n, 10)
		}
		if key == "resolution-status" {
			if e := store.ValidateResolutionStatus(parsed); e != nil {
				return nil, nil, false, fmt.Errorf("invalid choice: %s", value)
			}
		}
		if key == "pm-decision" {
			if e := store.ValidatePMDecision(parsed); e != nil {
				return nil, nil, false, fmt.Errorf("invalid choice: %s", value)
			}
		}
		v[key] = parsed
		if key == "verification-ref" {
			refs = append(refs, value)
		}
	}
	for _, key := range []string{"comment-key", "resolution-status"} {
		if _, ok := v[key]; !ok {
			return nil, nil, false, fmt.Errorf("required argument --%s", key)
		}
	}
	if id, ok := v["run"].(string); ok {
		if v["repo"] != nil || v["issue"] != nil {
			return nil, nil, false, fmt.Errorf("use --run or --repo with --issue")
		}
		if err := store.RunSelection(id, "", 0); err != nil {
			return nil, nil, false, err
		}
	} else {
		for _, key := range []string{"repo", "issue"} {
			if v[key] == nil {
				return nil, nil, false, fmt.Errorf("required argument --%s", key)
			}
		}
	}

	return v, refs, false, nil
}

// argparse recognizes negative decimal tokens as values, including Unicode Nd.
func resolutionValueToken(s string) bool {
	if !strings.HasPrefix(s, "-") || s == "-" || strings.Contains(s, " ") {
		return true
	}
	parts := strings.Split(s[1:], ".")
	if len(parts) > 2 {
		return false
	}
	for i, p := range parts {
		if p == "" && !(i == 0 && len(parts) == 2) {
			return false
		}
		for _, r := range p {
			if !pyint.Decimal(r) {
				return false
			}
		}
	}
	return true
}

// RunResolution mirrors app.record_review_comment_resolution.main. Keep the
// inner ValueError/RuntimeError handlers separate from store open/read/write.
func RunResolution(args []string, d ResolutionDependencies, out, errout io.Writer) int {
	usage := func(e error) int { fmt.Fprintf(errout, "%s\nerror: %s\n", resolutionUsage, e); return 2 }
	fail := func(e error) int {
		class := watcherrors.ResolutionClass(e)
		fmt.Fprintf(errout, "ERROR: %s: %s\n", class, resolutionErrorDetail(e))
		return 1
	}
	v, refs, help, e := parseResolution(args)
	if e != nil {
		return usage(e)
	}
	if help {
		fmt.Fprintln(out, resolutionUsage)
		return 0
	}
	f := store.ReviewCommentResolution{ResolutionStatus: v["resolution-status"].(string), PMDecision: v["pm-decision"], AddressedByCommitSHA: v["commit-sha"], VerificationSummary: v["verification-summary"], UserQuestion: v["user-question"], RejectionReplyID: v["github-reply-id"]}
	if refs != nil {
		f.VerificationRefs = refs
	}
	if e = store.ValidateCommentKey(v["comment-key"]); e != nil {
		return usage(e)
	}
	if e = store.ValidatePMDecision(f.PMDecision); e != nil {
		return usage(e)
	}
	if _, e = store.ValidateVerificationRefs(f.VerificationRefs); e != nil {
		return usage(e)
	}
	if e = store.ValidateReviewCommentResolution(f, store.ReviewCommentValidation{}); e != nil {
		return usage(e)
	}
	if d.setup != nil {
		var ok bool
		if d, ok = d.setup(); !ok {
			return 1
		}
	}
	db, e := d.Open()
	if e != nil {
		return fail(e)
	}
	closed := false
	defer func() {
		if !closed {
			db.Close()
		}
	}()
	// Store issue coordinates are machine integers; out-of-range CLI integers
	// fail here, after opening, rather than being misclassified as argparse errors.
	repo, _ := v["repo"].(string)
	runID, _ := v["run"].(string)
	issue := 0
	if issue64, ok := v["issue"].(*big.Int); ok {
		if !issue64.IsInt64() {
			return fail(reviewprotocol.NewError(reviewprotocol.ClassOverflowError, "issue exceeds store integer range"))
		}
		issue = int(issue64.Int64())
	}
	selected, e := db.ResolveRun(context.Background(), runID, repo, issue)
	if e != nil {
		return fail(e)
	}
	repo, issue = selected.Repo, selected.Issue
	key := v["comment-key"].(string)
	row, e := db.GetReviewComment(selected.ID, key)
	if e != nil {
		return fail(e)
	}
	e = func() error {
		validation := f
		if pyjson.Truthy(f.RejectionReplyID) {
			validation.RejectionReplyBodyHash = "pending-live-verification"
			validation.RejectionReplyAuthorLogin = "pending-live-verification"
		}
		if e := store.ValidateReviewCommentResolution(validation, store.ReviewCommentValidation{WatcherVerdict: row.WatcherVerdict, InitialWatcherVerdict: row.InitialWatcherVerdict, Source: row.Source}); e != nil {
			return e
		}
		if f.ResolutionStatus != "addressed" && row.InitialWatcherVerdict != "needs_pm_validation" && !(f.ResolutionStatus == "needs_user_judgment" && pyjson.Truthy(f.RejectionReplyID)) {
			return nil
		}
		pr := row.PRNumber
		var e error
		if f.ResolutionStatus == "addressed" {
			_, e = d.Verifier.VerifyAddressedCommit(repo, pr, textValue(f.AddressedByCommitSHA), row.Timestamp(), textValue(row.OriginalPath))
			return e
		}
		reality, e := d.Reality.FetchPRReality(repo, pr, 4)
		if e != nil {
			return e
		}
		if _, e = verifyCommentIdentity(row, reality); e != nil {
			return e
		}
		if (f.ResolutionStatus == "rejected" || f.ResolutionStatus == "needs_user_judgment") && pyjson.Truthy(f.RejectionReplyID) && row.Source == "inline_review" {
			actor, e := d.Actor.FetchAuthenticatedGitHubLogin()
			if e != nil {
				return e
			}
			hash, e := verifyInlineReply(row, reality, f.RejectionReplyID, actor, f.ResolutionStatus == "rejected")
			if e != nil {
				return e
			}
			f.RejectionReplyBodyHash = hash
			f.RejectionReplyAuthorLogin = actor
		}
		return nil
	}()
	if e != nil {
		var p *reviewprotocol.Error
		if errors.As(e, &p) {
			switch reviewprotocol.Class(p.Class) {
			case reviewprotocol.ClassValueError, reviewprotocol.ClassUnicodeError, reviewprotocol.ClassUnicodeDecodeError, reviewprotocol.ClassUnicodeEncodeError, reviewprotocol.ClassUnicodeTranslateError, reviewprotocol.ClassJSONDecodeError:
				return usage(e)
			case reviewprotocol.ClassRuntimeError, reviewprotocol.ClassNotImplementedError, reviewprotocol.ClassRecursionError, reviewprotocol.ClassAgentRunNotFound, herdr.ClassDeliveryNotAttempted, herdr.ClassDeliveryUncertain, herdr.ClassMalformedJSON, herdr.ClassServerAbsent,
				herdr.ClassHerdrTimeout, herdr.ClassCreationAmbiguous, herdr.ClassMissingAgent, herdr.ClassReplacedAgent,
				herdr.ClassAgentBlocked, herdr.ClassAgentUnknown, herdr.ClassLegacyIdentity, herdr.ClassHerdrRejected, herdr.ClassStartNotAttempted:
				return usage(fmt.Errorf("could not verify the requested review-comment resolution against GitHub: %s", e))
			}
		}
		return fail(e)
	}
	record, e := db.RecordReviewCommentResolution(selected.ID, key, f)
	if e != nil {
		return fail(e)
	}
	db.Close()
	closed = true
	fmt.Fprintf(errout, "%s#%d: review comment %s resolution_status=%s pm_decision=%s\n", repo, issue, record.CommentKey, record.ResolutionStatus, orNone(record.PMDecision))
	return 0
}

func verifyCommentIdentity(row *store.ReviewComment, reality prdata.PRReality) (prdata.ReviewComment, error) {
	if reality.PRNumber != strconv.Itoa(row.PRNumber) {
		return prdata.ReviewComment{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("GitHub returned PR #%s; expected #%s", reality.PRNumber, strconv.Itoa(row.PRNumber)))
	}
	for _, c := range reality.ReviewComments {
		id, e := c.GitHubCommentID()
		if e != nil {
			return prdata.ReviewComment{}, e
		}
		if !pyjson.Equal(id, row.GithubCommentID) {
			continue
		}
		key, e := c.StableKey()
		if e != nil {
			return prdata.ReviewComment{}, e
		}
		if key == row.CommentKey && c.BodyHash()[:12] == row.BodyHash {
			return c, nil
		}
	}
	return prdata.ReviewComment{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("comment %s is stale or its GitHub body/identity changed", row.CommentKey))
}

func verifyInlineReply(row *store.ReviewComment, reality prdata.PRReality, replyID any, actor string, requireResolved bool) (string, error) {
	if reality.ReviewThreadsError != "" {
		return "", reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, reality.ReviewThreadsError)
	}
	original, e := verifyCommentIdentity(row, reality)
	if e != nil {
		return "", e
	}
	originalID, e := original.GitHubCommentID()
	if e != nil {
		return "", e
	}
	var reply *prdata.ReviewComment
	for i := range reality.ReviewComments {
		c := &reality.ReviewComments[i]
		id, e := c.GitHubCommentID()
		if e != nil {
			return "", e
		}
		if pyjson.Equal(id, replyID) {
			reply = c
			break
		}
	}
	if reply == nil || reply.InReplyToID == nil || reply.InReplyToID.Cmp(originalID) != 0 {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("GitHub reply %s is missing or is not a reply to comment %s", pyjson.Str(replyID), row.GithubCommentID.String()))
	}
	if reply.Author == "" || pytext.Fold(reply.Author) != pytext.Fold(actor) {
		author := reply.Author
		if author == "" {
			author = "unknown"
		}
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("GitHub reply %s was authored by %s, not the authenticated PM actor %s", pyjson.Str(replyID), author, actor))
	}
	body := pytext.Strip(reply.Body)
	if body == "" || utf8.RuneCountInString(body) > 800 {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "the GitHub rejection reply must be non-empty and concise (at most 800 characters)")
	}
	for _, thread := range reality.ReviewThreads {
		hasOriginal, hasReply := false, false
		for _, id := range thread.CommentIDs {
			hasOriginal = hasOriginal || pyjson.Equal(id, row.GithubCommentID)
			hasReply = hasReply || pyjson.Equal(id, replyID)
		}
		if hasOriginal && hasReply {
			if thread.IsResolved || !requireResolved {
				return reply.BodyHash()[:12], nil
			}
			break
		}
	}
	return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "the inline rejection reply and original comment must belong to the same GitHub thread and that thread must be resolved")
}

func textValue(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case *string:
		if v != nil {
			return *v
		}
	}
	return ""
}
func orNone(v *string) string {
	if v == nil {
		return "None"
	}
	return *v
}
