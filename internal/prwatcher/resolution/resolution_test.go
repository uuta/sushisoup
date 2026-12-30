package resolution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/prdata"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pyerrors"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func resolutionArgs(status string, more ...string) []string {
	return append([]string{"--repo", "o/r", "--issue", "41", "--comment-key", "1:abc", "--resolution-status", status}, more...)
}
func resolutionRow() *pyjson.Object {
	return pyjson.O("comment_key", "1:abc", "pr_number", 41, "watcher_verdict", "valid_optional", "initial_watcher_verdict", "valid_optional", "original_created_at", "2026-01-01T00:00:00Z", "original_path", "lib/a.dart")
}

type resolutionHarness struct {
	db          *MockStore
	verifier    *MockCommitVerifier
	reality     *MockRealityFetcher
	actor       *MockActorFetcher
	opens       int
	out, stderr bytes.Buffer
}

func resolutionTest(t *testing.T) *resolutionHarness {
	db := NewMockStore(t)
	db.EXPECT().ResolveRun(mock.Anything, "", "o/r", mock.Anything).RunAndReturn(func(_ context.Context, _, repo string, issue int) (store.LauncherRun, error) {
		return store.LauncherRun{ID: "selected-run", Run: store.Run{Repo: repo, Issue: issue}}, nil
	}).Maybe()
	return &resolutionHarness{db: db, verifier: NewMockCommitVerifier(t), reality: NewMockRealityFetcher(t), actor: NewMockActorFetcher(t)}
}
func (h *resolutionHarness) run(args []string) int {
	return RunResolution(args, ResolutionDependencies{Open: func() (Store, error) { h.opens++; return h.db, nil }, Verifier: h.verifier, Reality: h.reality, Actor: h.actor}, &h.out, &h.stderr)
}
func (h *resolutionHarness) read(row *pyjson.Object) {
	h.db.EXPECT().GetReviewComment("selected-run", "1:abc").Return(fixtureAs[store.ReviewComment](row), nil).Once()
	h.db.EXPECT().Close().Once()
}
func (h *resolutionHarness) write(check func(store.ReviewCommentResolution) bool) {
	h.db.EXPECT().RecordReviewCommentResolution("selected-run", "1:abc", mock.MatchedBy(check)).Return(fixtureAs[store.ReviewComment](pyjson.O("comment_key", "1:abc", "resolution_status", "addressed", "pm_decision", nil)), nil).Once()
}

// app.record_review_comment_resolution.main: invalid requests never open a DB.
func TestResolutionDBFree(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		message string
	}{
		{"missing_sha", resolutionArgs("addressed", "--verification-summary", "done"), "resolution_status 'addressed' requires addressed_by_commit_sha"},
		{"missing_summary", resolutionArgs("addressed", "--commit-sha", "sha"), "resolution_status 'addressed' requires verification_summary"},
		{"rejection_reason", resolutionArgs("rejected"), "resolution_status 'rejected' requires a reason in verification_summary"},
		{"question_reason", resolutionArgs("needs_user_judgment"), "resolution_status 'needs_user_judgment' requires a reason in verification_summary"},
		{"invalid_request", resolutionArgs("addressed"), "resolution_status 'addressed' requires addressed_by_commit_sha"},
		{"required", nil, "required"},
		{"unknown_status", resolutionArgs("bogus"), "invalid choice"},
		{"bad_decision", resolutionArgs("unresolved", "--pm-decision", "bogus"), "invalid choice"},
		{"bad_issue", []string{"--issue", "1.0"}, "invalid literal"},
		{"bad_reply", resolutionArgs("unresolved", "--github-reply-id", "1.0"), "invalid literal"},
		{"unknown_flag", resolutionArgs("unresolved", "--pr", "1"), "unrecognized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := resolutionTest(t)
			require.Equal(t, 2, h.run(tc.args))
			require.Zero(t, h.opens)
			require.Contains(t, h.stderr.String(), "usage:")
			require.Contains(t, h.stderr.String(), "error: "+tc.message)
		})
	}
	for _, key := range []string{"nocolon", ":abc", "1:", "  :  "} {
		t.Run("bad_key_"+key, func(t *testing.T) {
			h := resolutionTest(t)
			a := resolutionArgs("unresolved")
			a[5] = key
			require.Equal(t, 2, h.run(a))
			require.Zero(t, h.opens)
			require.Contains(t, h.stderr.String(), "comment_key must be 'github_comment_id:body_hash' with non-empty parts")
		})
	}
	for _, flag := range []string{"--repo", "--issue", "--comment-key", "--resolution-status"} {
		t.Run("missing_"+flag, func(t *testing.T) {
			h := resolutionTest(t)
			a := resolutionArgs("unresolved")
			for i := 0; i < len(a); i += 2 {
				if a[i] == flag {
					a = append(a[:i], a[i+2:]...)
					break
				}
			}
			require.Equal(t, 2, h.run(a))
			require.Zero(t, h.opens)
		})
	}
	t.Run("help", func(t *testing.T) {
		h := resolutionTest(t)
		require.Zero(t, h.run([]string{"--help"}))
		require.Zero(t, h.opens)
		require.Contains(t, h.out.String(), "--github-reply-id")
	})
}

func TestResolutionAddressed(t *testing.T) {
	for _, refs := range [][]string{nil, {"https://a", "https://b"}} {
		t.Run(strings.Join(refs, ","), func(t *testing.T) {
			h := resolutionTest(t)
			row := resolutionRow()
			h.read(row)
			h.verifier.EXPECT().VerifyAddressedCommit("o/r", 41, "b6cd1ad", row.Get("original_created_at"), "lib/a.dart").Return("b6cd1ad00000000", nil).Once()
			h.write(func(f store.ReviewCommentResolution) bool {
				require.Equal(t, "addressed", f.ResolutionStatus)
				require.Equal(t, "b6cd1ad", f.AddressedByCommitSHA)
				require.Equal(t, "valid_must_fix", f.PMDecision)
				require.Equal(t, "guarded; tests green", f.VerificationSummary)
				if refs == nil {
					require.Nil(t, f.VerificationRefs)
				} else {
					require.Equal(t, []any{"https://a", "https://b"}, f.VerificationRefs)
				}
				return true
			})
			a := resolutionArgs("addressed", "--pm-decision", "valid_must_fix", "--commit-sha", "b6cd1ad", "--verification-summary", "guarded; tests green")
			for _, r := range refs {
				a = append(a, "--verification-ref", r)
			}
			require.Zero(t, h.run(a))
			require.Equal(t, 1, h.opens)
			require.Equal(t, "o/r#41: review comment 1:abc resolution_status=addressed pm_decision=None\n", h.stderr.String())
		})
	}
}

func TestResolutionVerificationFailures(t *testing.T) {
	for _, class := range []string{"ValueError", "UnicodeDecodeError", "JSONDecodeError", "RuntimeError", "AgentRunNotFound", "KeyError", "AttributeError", "TypeError"} {
		t.Run(class, func(t *testing.T) {
			h := resolutionTest(t)
			h.read(resolutionRow())
			h.verifier.EXPECT().VerifyAddressedCommit("o/r", 41, "sha", "2026-01-01T00:00:00Z", "lib/a.dart").Return("", reviewprotocol.NewError(reviewprotocol.Class(class), "failed check")).Once()
			code := h.run(resolutionArgs("addressed", "--commit-sha", "sha", "--verification-summary", "done"))
			want := "error: failed check\n"
			if class == "RuntimeError" || class == "AgentRunNotFound" {
				want = "error: could not verify the requested review-comment resolution against GitHub: failed check\n"
			}
			if class == "KeyError" || class == "AttributeError" || class == "TypeError" {
				require.Equal(t, 1, code)
				require.Equal(t, "ERROR: "+class+": failed check\n", h.stderr.String())
			} else {
				require.Equal(t, 2, code)
				require.Contains(t, h.stderr.String(), want)
			}
		})
	}
}

func TestResolutionOutsideErrors(t *testing.T) {
	for _, stage := range []string{"open", "read", "write"} {
		for _, class := range []string{"RuntimeError", "ValueError", "UnicodeDecodeError", "DatabaseError"} {
			t.Run(stage+class, func(t *testing.T) {
				h := resolutionTest(t)
				e := reviewprotocol.NewError(reviewprotocol.Class(class), "failure")
				if stage == "open" {
					code := RunResolution(resolutionArgs("unresolved"), ResolutionDependencies{Open: func() (Store, error) { return nil, e }}, &h.out, &h.stderr)
					require.Equal(t, 1, code)
				} else {
					h.db.EXPECT().Close().Once()
					if stage == "read" {
						h.db.EXPECT().GetReviewComment("selected-run", "1:abc").Return(nil, e).Once()
					} else {
						h.db.EXPECT().GetReviewComment("selected-run", "1:abc").Return(fixtureAs[store.ReviewComment](resolutionRow()), nil).Once()
						h.db.EXPECT().RecordReviewCommentResolution("selected-run", "1:abc", mock.Anything).Return(nil, e).Once()
					}
					require.Equal(t, 1, h.run(resolutionArgs("unresolved")))
				}
				require.Equal(t, "ERROR: "+class+": failure\n", h.stderr.String())
			})
		}
	}
	t.Run("untyped_error", func(t *testing.T) {
		h := resolutionTest(t)
		require.Equal(t, 1, RunResolution(resolutionArgs("unresolved"), ResolutionDependencies{Open: func() (Store, error) { return nil, errors.New("DB unavailable") }}, &h.out, &h.stderr))
		require.NotContains(t, h.stderr.String(), "DB unavailable")
	})
}

func TestResolutionBlockingAndNonAddressed(t *testing.T) {
	for _, v := range []string{"valid_must_fix", "needs_user_judgment", "valid_optional", "invalid"} {
		t.Run(v, func(t *testing.T) {
			h := resolutionTest(t)
			row := resolutionRow()
			row.Set("watcher_verdict", v)
			row.Set("initial_watcher_verdict", v)
			h.read(row)
			blocking := v == "valid_must_fix" || v == "needs_user_judgment"
			if !blocking {
				h.write(func(f store.ReviewCommentResolution) bool { return f.ResolutionStatus == "rejected" })
			}
			rc := h.run(resolutionArgs("rejected", "--verification-summary", "optional follow-up"))
			if blocking {
				require.Equal(t, 2, rc)
				require.Contains(t, h.stderr.String(), "resolution_status 'rejected' is not allowed for a comment the watcher judged '"+v+"': record 'addressed' with a verified fix commit, or escalate to a human with resolution_status 'needs_user_judgment'")
			} else {
				require.Zero(t, rc)
			}
		})
	}
	t.Run("escalation", func(t *testing.T) {
		h := resolutionTest(t)
		row := resolutionRow()
		row.Set("watcher_verdict", "valid_must_fix")
		h.read(row)
		h.write(func(f store.ReviewCommentResolution) bool { return f.ResolutionStatus == "needs_user_judgment" })
		require.Zero(t, h.run(resolutionArgs("needs_user_judgment", "--verification-summary", "product decision")))
	})
}

func inlineReality() (*pyjson.Object, prdata.PRReality) {
	original := prdata.ReviewComment{CommentID: "1", Body: "Use the newer API", Source: "inline"}
	reply := prdata.ReviewComment{CommentID: "777", Body: "Official docs show this API is unavailable.", Author: "pm-user", InReplyToID: big.NewInt(1)}
	key, _ := original.StableKey()
	row := resolutionRow()
	row.Set("comment_key", key)
	row.Set("github_comment_id", big.NewInt(1))
	row.Set("body_hash", original.BodyHash()[:12])
	row.Set("watcher_verdict", "needs_pm_validation")
	row.Set("initial_watcher_verdict", "needs_pm_validation")
	row.Set("source", "inline_review")
	return row, prdata.PRReality{PRNumber: "41", ReviewComments: []prdata.ReviewComment{original, reply}, ReviewThreads: []prdata.ReviewThread{{IsResolved: true, CommentIDs: []*big.Int{big.NewInt(1), big.NewInt(777)}}}}
}
func TestResolutionInline(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"verified", ""}, {"reviewer_reply", "GitHub reply 777 was authored by reviewer-user, not the authenticated PM actor pm-user"},
		{"stale", "is stale or its GitHub body/identity changed"},
		{"wrong_pr", "GitHub returned PR #42; expected #41"},
		{"outage", "could not verify the requested review-comment resolution against GitHub: threads unavailable"},
		{"missing_reply", "GitHub reply 777 is missing or is not a reply to comment 1"},
		{"wrong_parent", "GitHub reply 777 is missing or is not a reply to comment 1"},
		{"unknown_author", "GitHub reply 777 was authored by unknown, not the authenticated PM actor pm-user"},
		{"blank_body", "the GitHub rejection reply must be non-empty and concise (at most 800 characters)"},
		{"long_body", "the GitHub rejection reply must be non-empty and concise (at most 800 characters)"},
		{"open_thread", "the inline rejection reply and original comment must belong to the same GitHub thread and that thread must be resolved"},
		{"different_thread", "the inline rejection reply and original comment must belong to the same GitHub thread and that thread must be resolved"},
		{"casefold", ""}, {"codepoints_and_strip", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := resolutionTest(t)
			row, r := inlineReality()
			switch tc.name {
			case "reviewer_reply":
				r.ReviewComments[1].Author = "reviewer-user"
			case "stale":
				r.ReviewComments[0].Body = "Edited claim"
			case "wrong_pr":
				r.PRNumber = "42"
			case "outage":
				r.ReviewThreadsError = "threads unavailable"
			case "missing_reply":
				r.ReviewComments = r.ReviewComments[:1]
			case "wrong_parent":
				r.ReviewComments[1].InReplyToID = big.NewInt(2)
			case "unknown_author":
				r.ReviewComments[1].Author = ""
			case "blank_body":
				r.ReviewComments[1].Body = "\x1c\u0085"
			case "long_body":
				r.ReviewComments[1].Body = strings.Repeat("字", 801)
			case "open_thread":
				r.ReviewThreads[0].IsResolved = false
			case "different_thread":
				r.ReviewThreads = []prdata.ReviewThread{{IsResolved: true, CommentIDs: []*big.Int{big.NewInt(1)}}, {IsResolved: true, CommentIDs: []*big.Int{big.NewInt(777)}}}
			case "casefold":
				r.ReviewComments[1].Author = "PM-uſer"
			case "codepoints_and_strip":
				r.ReviewComments[1].Body = "\x1c" + strings.Repeat("字", 800) + "\x1f"
			}
			key := row.Get("comment_key").(string)
			h.db.EXPECT().GetReviewComment("selected-run", key).Return(fixtureAs[store.ReviewComment](row), nil).Once()
			h.db.EXPECT().Close().Once()
			h.reality.EXPECT().FetchPRReality("o/r", 41, 4).Return(r, nil).Once()
			if tc.name != "stale" && tc.name != "wrong_pr" {
				h.actor.EXPECT().FetchAuthenticatedGitHubLogin().Return("pm-user", nil).Once()
			}
			if tc.want == "" {
				h.db.EXPECT().RecordReviewCommentResolution("selected-run", key, mock.MatchedBy(func(f store.ReviewCommentResolution) bool {
					require.Equal(t, "pm-user", f.RejectionReplyAuthorLogin)
					require.Equal(t, r.ReviewComments[1].BodyHash()[:12], f.RejectionReplyBodyHash)
					require.Equal(t, big.NewInt(777), f.RejectionReplyID)
					return true
				})).Return(fixtureAs[store.ReviewComment](pyjson.O("comment_key", key, "resolution_status", "rejected", "pm_decision", "invalid")), nil).Once()
			}
			a := resolutionArgs("rejected", "--pm-decision", "invalid", "--verification-summary", "docs and runtime prove it", "--verification-ref", "tests/runtime.log", "--github-reply-id", "777")
			a[5] = key
			code := h.run(a)
			if tc.want == "" {
				require.Zero(t, code)
				require.Contains(t, h.stderr.String(), "resolution_status=rejected pm_decision=invalid\n")
			} else {
				require.Equal(t, 2, code)
				require.Contains(t, h.stderr.String(), tc.want)
			}
		})
	}
}

func TestResolutionAwaitingValidation(t *testing.T) {
	for _, tc := range []struct {
		name, status, decision, source, summary, question string
		refs                                              bool
		want                                              string
	}{
		{"confirm", "unresolved", "valid_must_fix", "top_level", "confirmed", "", true, ""},
		{"reject_top_level", "rejected", "invalid", "top_level", "disproved", "", true, ""},
		{"escalate", "needs_user_judgment", "needs_user_judgment", "inline_review", "policy", "Which policy?", false, ""},
		{"confirm_missing_refs", "unresolved", "valid_must_fix", "top_level", "confirmed", "", false, "confirming valid_must_fix requires at least one non-empty durable verification_ref"},
		{"reject_missing_reply", "rejected", "invalid", "inline_review", "disproved", "", true, "rejecting an inline needs_pm_validation comment requires a verified GitHub rejection_reply_id"},
		{"address_missing_decision", "addressed", "", "inline_review", "fixed", "", false, "addressing a needs_pm_validation comment requires the explicit PM decision 'valid_must_fix'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := resolutionTest(t)
			row, r := inlineReality()
			row.Set("source", tc.source)
			key := row.Get("comment_key").(string)
			h.db.EXPECT().GetReviewComment("selected-run", key).Return(fixtureAs[store.ReviewComment](row), nil).Once()
			h.db.EXPECT().Close().Once()
			if tc.want == "" {
				h.reality.EXPECT().FetchPRReality("o/r", 41, 4).Return(r, nil).Once()
				h.db.EXPECT().RecordReviewCommentResolution("selected-run", key, mock.MatchedBy(func(f store.ReviewCommentResolution) bool {
					return f.ResolutionStatus == tc.status && f.RejectionReplyAuthorLogin == nil
				})).Return(fixtureAs[store.ReviewComment](pyjson.O("comment_key", key)), nil).Once()
			}
			a := resolutionArgs(tc.status, "--verification-summary", tc.summary)
			a[5] = key
			if tc.decision != "" {
				a = append(a, "--pm-decision", tc.decision)
			}
			if tc.refs {
				a = append(a, "--verification-ref", "tests/evidence")
			}
			if tc.question != "" {
				a = append(a, "--user-question", tc.question)
			}
			if tc.status == "addressed" {
				a = append(a, "--commit-sha", "sha")
			}
			code := h.run(a)
			if tc.want == "" {
				require.Zero(t, code)
			} else {
				require.Equal(t, 2, code)
				require.Contains(t, h.stderr.String(), "error: "+tc.want+"\n")
			}
		})
	}
}

func TestResolutionPythonIntegers(t *testing.T) {
	for _, number := range []string{"41", "+4_1", "\u0085４_١\u0085"} {
		t.Run(number, func(t *testing.T) {
			h := resolutionTest(t)
			h.read(resolutionRow())
			h.write(func(f store.ReviewCommentResolution) bool { return f.RejectionReplyID.(*big.Int).String() == "777" })
			a := resolutionArgs("unresolved", "--github-reply-id", "+７_٧７")
			a[3] = number
			require.Zero(t, h.run(a))
		})
	}
}

func TestResolutionValidationOrder(t *testing.T) {
	t.Run("key_before_summary", func(t *testing.T) {
		h := resolutionTest(t)
		a := resolutionArgs("addressed")
		a[5] = "bad"
		require.Equal(t, 2, h.run(a))
		require.Contains(t, h.stderr.String(), "comment_key must be")
		require.Zero(t, h.opens)
	})
	t.Run("blocking_before_live", func(t *testing.T) {
		h := resolutionTest(t)
		r := resolutionRow()
		r.Set("watcher_verdict", "valid_must_fix")
		r.Set("initial_watcher_verdict", "needs_pm_validation")
		h.read(r)
		require.Equal(t, 2, h.run(resolutionArgs("rejected", "--verification-summary", "reason")))
		require.Contains(t, h.stderr.String(), "watcher judged 'valid_must_fix'")
	})
	t.Run("initial_verdict_controls_fetch", func(t *testing.T) {
		h := resolutionTest(t)
		r := resolutionRow()
		r.Set("watcher_verdict", "needs_pm_validation")
		h.read(r)
		h.write(func(f store.ReviewCommentResolution) bool { return true })
		require.Zero(t, h.run(resolutionArgs("unresolved")))
	})
	t.Run("first_matching_thread_must_be_resolved", func(t *testing.T) {
		r, live := inlineReality()
		live.ReviewThreads = append([]prdata.ReviewThread{{CommentIDs: []*big.Int{big.NewInt(1), big.NewInt(777)}}}, live.ReviewThreads...)
		_, e := verifyInlineReply(fixtureAs[store.ReviewComment](r), live, big.NewInt(777), "pm-user", true)
		require.EqualError(t, e, "the inline rejection reply and original comment must belong to the same GitHub thread and that thread must be resolved")
	})
}

func TestResolutionArgparse(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		ok   bool
	}{
		{"negative", resolutionArgs("unresolved", "--github-reply-id", "-７７７"), true},
		{"abbreviation", []string{"--rep=o/r", "--iss=41", "--comment-k=1:abc", "--resolution-s=unresolved"}, true},
		{"ambiguous", resolutionArgs("unresolved", "--verification", "evidence"), false},
		{"option_as_value", resolutionArgs("addressed", "--commit-sha", "-h"), false},
		{"invalid_earlier_choice", resolutionArgs("bogus", "--resolution-status", "unresolved"), false},
		{"invalid_earlier_int", append([]string{"--issue", "bad"}, resolutionArgs("unresolved")...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, e := parseResolution(tc.args)
			if tc.ok {
				require.NoError(t, e)
			} else {
				require.Error(t, e)
			}
		})
	}
}

// app.record_review_comment_resolution.main's int() flags reject these control
// characters even though Python str.strip() considers them whitespace.
func TestResolutionIntegerControlWhitespace(t *testing.T) {
	for _, flag := range []string{"--issue", "--github-reply-id"} {
		for _, control := range []rune{0x1c, 0x1d, 0x1e, 0x1f} {
			for _, value := range []string{string(control) + "41", "41" + string(control)} {
				t.Run(fmt.Sprintf("%s/%q", flag, value), func(t *testing.T) {
					h := resolutionTest(t)
					a := append(resolutionArgs("unresolved"), flag, value)
					require.Equal(t, 2, h.run(a))
					require.Zero(t, h.opens)
					require.Contains(t, h.stderr.String(), "error: invalid literal for int()")
				})
			}
		}
	}
}

// Native production errors must use Python classes, not Go type names. All
// three store boundaries remain exit 1 even for ValueError-family DB errors.
func TestResolutionNativeStoreErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		class string
	}{
		{"identity", &store.IdentityError{Reason: "missing identity"}, "ConfigError"},
		{"parse_config", pgconn.NewParseConfigError("postgres://secret-sentinel@localhost/test", "invalid setting", errors.New("invalid integer")), "ProgrammingError"},
		{"network", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection lost")}, "OperationalError"},
		{"undefined_table", &pgconn.PgError{Code: "42P01", Message: "missing table"}, "UndefinedTable"},
		{"unique_violation", &pgconn.PgError{Code: "23505", Message: "duplicate"}, "UniqueViolation"},
		{"invalid_text", &pgconn.PgError{Code: "22P02", Message: "invalid text"}, "InvalidTextRepresentation"},
		{"connection_exception", &pgconn.PgError{Code: "08000", Message: "connection exception"}, "ConnectionException"},
		{"unknown_sqlstate", &pgconn.PgError{Code: "ZZ999", Message: "extension error"}, "DatabaseError"},
		{"extension_data_error", &pgconn.PgError{Code: "22ZZZ", Message: "extension data error"}, "DataError"},
	} {
		for _, stage := range []string{"open", "read", "write"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				h := resolutionTest(t)
				err := fmt.Errorf("wrapped: %w", tc.err)
				if stage == "open" {
					require.Equal(t, 1, RunResolution(resolutionArgs("unresolved"), ResolutionDependencies{Open: func() (Store, error) { return nil, err }}, &h.out, &h.stderr))
				} else {
					h.db.EXPECT().Close().Once()
					if stage == "read" {
						h.db.EXPECT().GetReviewComment("selected-run", "1:abc").Return(nil, err).Once()
					} else {
						h.db.EXPECT().GetReviewComment("selected-run", "1:abc").Return(fixtureAs[store.ReviewComment](resolutionRow()), nil).Once()
						h.db.EXPECT().RecordReviewCommentResolution("selected-run", "1:abc", mock.Anything).Return(nil, err).Once()
					}
					require.Equal(t, 1, h.run(resolutionArgs("unresolved")))
				}
				detail := "review-comment resolution failed"
				if tc.name == "identity" {
					detail = "missing identity"
				}
				require.Equal(t, "ERROR: "+tc.class+": "+detail+"\n", h.stderr.String())
				require.NotContains(t, h.stderr.String(), "secret-sentinel")
			})
		}
	}
}

func TestResolutionConnectAndSQLStateClasses(t *testing.T) {
	// ConnectError's details are private to pgconn; only classify the type here.
	require.Equal(t, "OperationalError", watcherrors.ResolutionClass(&pgconn.ConnectError{}))
	// An uninitialized driver produces its real connection-state error without
	// creating a socket or opening a database, like the closed-connection path.
	_, err := new(pgconn.PgConn).Exec(context.Background(), "select 1").ReadAll()
	require.Error(t, err)
	require.Equal(t, "OperationalError", watcherrors.ResolutionClass(err))
	for code, class := range pyerrors.PostgresClasses {
		require.Equal(t, class, watcherrors.ResolutionClass(&pgconn.PgError{Code: code}), code)
	}
}

func TestResolutionMissingConfiguration(t *testing.T) {
	// Use the production validator with an explicit empty lookup; never call
	// store.Open or inspect the ambient database configuration in a CLI test.
	_, _, err := store.Environment(func(string) string { return "" })
	require.Error(t, err)
	var out, stderr bytes.Buffer
	require.Equal(t, 1, RunResolution(resolutionArgs("unresolved"), ResolutionDependencies{Open: func() (Store, error) { return nil, err }}, &out, &stderr))
	require.Equal(t, "ERROR: ConfigError: SUSHISOUP_DATABASE_URL is required and must be non-empty\n", stderr.String())
}
func TestRecordQuestionReply(t *testing.T) {
	for _, mode := range []string{"open_thread", "wrong_author", "wrong_parent", "thread_outage"} {
		t.Run(mode, func(t *testing.T) {
			h := resolutionTest(t)
			row, r := inlineReality()
			r.ReviewThreads[0].IsResolved = false
			if mode == "wrong_author" {
				r.ReviewComments[1].Author = "other"
			}
			if mode == "wrong_parent" {
				r.ReviewComments[1].InReplyToID = big.NewInt(99)
			}
			if mode == "thread_outage" {
				r.ReviewThreadsError = "unavailable"
			}
			key := pyjson.Str(row.Get("comment_key"))
			h.db.EXPECT().GetReviewComment("selected-run", key).Return(fixtureAs[store.ReviewComment](row), nil).Once()
			h.db.EXPECT().Close().Once()
			h.reality.EXPECT().FetchPRReality("o/r", 41, 4).Return(r, nil).Once()
			h.actor.EXPECT().FetchAuthenticatedGitHubLogin().Return("pm-user", nil).Once()
			if mode == "open_thread" {
				h.db.EXPECT().RecordReviewCommentResolution("selected-run", key, mock.MatchedBy(func(f store.ReviewCommentResolution) bool {
					return pyjson.Equal(f.RejectionReplyID, 777) && f.RejectionReplyAuthorLogin == "pm-user" && f.RejectionReplyBodyHash == r.ReviewComments[1].BodyHash()[:12]
				})).Return(fixtureAs[store.ReviewComment](row), nil).Once()
			}
			args := resolutionArgs("needs_user_judgment", "--pm-decision", "needs_user_judgment", "--verification-summary", "policy decision", "--user-question", "Which speed?", "--github-reply-id", "777")
			args[5] = key
			code := h.run(args)
			if mode == "open_thread" {
				require.Zero(t, code, h.stderr.String())
			} else {
				require.NotZero(t, code)
				require.True(t, strings.Contains(h.stderr.String(), "error:"), h.stderr.String())
			}
		})
	}
}
