package prwatcher

import (
	"bytes"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/pyint"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const jobURL = "https://github.com/o/r/actions/runs/1/job/2"

func class(t *testing.T, err error, want string) {
	t.Helper()
	var e *reviewprotocol.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, want, e.Class)
}
func client(t *testing.T) (*Client, *MockGitHub, *bytes.Buffer) {
	t.Helper()
	g := NewMockGitHub(t)
	b := new(bytes.Buffer)
	return &Client{GitHub: g, LookupEnv: func(string) string { return "" }, Stderr: b}, g, b
}
func expect(g *MockGitHub, args []string, code int, out, stderr string) {
	g.EXPECT().Run(args).Return(Result{Code: code, Out: out, Err: stderr}, nil).Once()
}
func view(status string) string {
	return fmt.Sprintf(`{"databaseId":1,"headSha":"abc","status":%q,"jobs":[{"databaseId":2,"url":%q}]}`, status, jobURL)
}

var runArgs = []string{"gh", "run", "view", "1", "--repo", "o/r", "--json", "databaseId,headSha,status,jobs"}
var headArgs = []string{"gh", "pr", "view", "45", "--repo", "o/r", "--json", "headRefOid"}

func checkArgs(required bool) []string {
	a := []string{"gh", "pr", "checks", "45", "--repo", "o/r"}
	if required {
		a = append(a, "--required")
	}
	return append(a, "--json", "name,state,link,bucket,workflow,description")
}
func rawCheck(bucket string) string {
	return fmt.Sprintf(`[{"name":"test","state":"FAILURE","bucket":%q,"link":%q,"workflow":"CI","description":"font missing token=secret"}]`, bucket, jobURL)
}
func rollup() any { return []any{pyjson.O("context", "test", "targetUrl", jobURL)} }

// _run: subprocess completion, strict UTF-8, universal newlines.
func TestRunner(t *testing.T) {
	for _, tt := range []struct {
		name, script, out, stderr, errClass string
		code                                int
	}{
		{name: "success", script: "printf 'a\\r\\nb\\rc'; printf 'e\\r\\nf\\rg' >&2", out: "a\nb\nc", stderr: "e\nf\ng"},
		{name: "signal", script: "kill -TERM $$", code: -15},
		{name: "failed", script: "printf out; printf err >&2; exit 8", out: "out", stderr: "err", code: 8},
		{name: "exit one", script: "exit 1", code: 1},
		{name: "bad stdout", script: "printf '\\377'", errClass: "UnicodeDecodeError"},
		{name: "bad stderr", script: "printf '\\377' >&2", errClass: "UnicodeDecodeError"},
		{name: "missing", errClass: "FileNotFoundError"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "gh")
			if tt.script != "" {
				require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\n"+tt.script+"\n"), 0700))
			}
			r, e := (Runner{}).Run([]string{p})
			if tt.errClass != "" {
				class(t, e, tt.errClass)
				return
			}
			require.NoError(t, e)
			require.Equal(t, Result{Out: tt.out, Err: tt.stderr, Code: tt.code}, r)
		})
	}
}

// _actions_job_ref / _github_host URL compatibility table.
func TestActionsJobURL(t *testing.T) {
	for _, tt := range []struct {
		name, url, repo, host string
		valid                 bool
	}{
		{"normal", jobURL, "o/r", "", true}, {"case", "HTTPS://GITHUB.COM/O/R/actions/runs/1/job/2", "o/r", "", true},
		{"casefold", "https://github.com/ſ/r/actions/runs/1/job/2", "s/r", "", true},
		{"leading controls", "\x00\x1f " + jobURL, "o/r", "", true},
		{"newline id", strings.Replace(jobURL, "job/2", "job/2\n3", 1), "o/r", "", true},
		{"tabs", strings.Replace(jobURL, "github", "git\thub", 1), "o/r", "", true},
		{"empty query fragment", jobURL + "?#", "o/r", "", true},
		{"dotted I", strings.Replace(jobURL, "github.com", "GİTHUB.COM", 1), "o/r", "", false},
		{"port", strings.Replace(jobURL, "github.com", "github.com:443", 1), "o/r", "", false},
		{"empty username", strings.Replace(jobURL, "github.com", "@github.com", 1), "o/r", "", false},
		{"username", strings.Replace(jobURL, "github.com", "user@github.com", 1), "o/r", "", false},
		{"blank host", jobURL, "o/r", " \t", false},
		{"configured port", strings.Replace(jobURL, "github.com", "github.com:443", 1), "o/r", "github.com:443", true},
		{"invalid bracket host", "https://[abc]/o/r/actions/runs/1/job/2", "o/r", "[abc]", false},
		{"prefix before bracket", "https://a[::1]/o/r/actions/runs/1/job/2", "o/r", "a[::1]", false},
		{"suffix after bracket", "https://[::1]junk/o/r/actions/runs/1/job/2", "o/r", "[::1]junk", false},
		{"nfkc delimiter", "https://git／hub/o/r/actions/runs/1/job/2", "o/r", "git／hub", false},
		{"ipv6", "https://[::1]/o/r/actions/runs/1/job/2", "o/r", "[::1]", true}, {"enterprise", strings.Replace(jobURL, "github.com", "git.example", 1), "o/r", " GIT.EXAMPLE ", true},
		{"foreign host", strings.Replace(jobURL, "github.com", "evil.example", 1), "o/r", "", false},
		{"foreign repo", jobURL, "other/r", "", false}, {"http", strings.Replace(jobURL, "https:", "http:", 1), "o/r", "", false},
		{"query", jobURL + "?x", "o/r", "", false}, {"fragment", jobURL + "#x", "o/r", "", false},
		{"extra path", jobURL + "/extra", "o/r", "", false}, {"zero run", strings.Replace(jobURL, "runs/1", "runs/0", 1), "o/r", "", false},
		{"unicode run", strings.Replace(jobURL, "runs/1", "runs/1٢", 1), "o/r", "", false},
		{"zero job", strings.Replace(jobURL, "job/2", "job/0", 1), "o/r", "", false},
		{"unicode job", strings.Replace(jobURL, "job/2", "job/٢", 1), "o/r", "", false},
		{"bad authority", "https://[github.com/o/r/actions/runs/1/job/2", "o/r", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			_ = g
			c.LookupEnv = func(string) string { return tt.host }
			ref := c.ActionsJobRef(tt.url, tt.repo)
			require.Equal(t, tt.valid, ref != nil)
			if ref != nil {
				require.Equal(t, "1", ref.RunID)
				require.Equal(t, "1", c.ActionsRunID(tt.url, tt.repo))
			} else {
				require.Empty(t, c.ActionsRunID(tt.url, tt.repo))
				o, e := c.FetchActionsJobObservation(tt.repo, tt.url, "abc")
				require.NoError(t, e)
				require.Equal(t, Invalid, o.State)
				evidence, e := c.FetchCheckFailureEvidence(tt.repo, pyjson.O("link", tt.url), "abc")
				require.NoError(t, e)
				require.Empty(t, evidence)
			}
		})
	}
}

// redact_failure_text / redact_failure_evidence regex compatibility tables.
func TestRedaction(t *testing.T) {
	// Python's four regexes: both neighbors, Unicode word boundaries, and IGNORECASE.
	for _, key := range []string{"token", "secret", "password", "passwd", "api_key", "api-key", "api key", "authorization", "authorızation", "authorİzation"} {
		for _, tt := range []struct {
			left, right string
			redact      bool
		}{{"", "", true}, {"é", "", false}, {"", "é", false}, {"é", "é", false}, {"中", "", false}, {"", "中", false}, {"!", "", true}} {
			input := tt.left + key + tt.right + "\u0085=\u001cvalue"
			want := input
			if tt.redact {
				want = tt.left + key + tt.right + "\u0085=\u001c[REDACTED]"
			}
			require.Equal(t, want, RedactFailureText(input), input)
		}
	}
	for _, tt := range []struct{ in, want string }{
		{"bearer xyz", "Bearer [REDACTED]"}, {"ébearer bearer xyz", "ébearer Bearer [REDACTED]"}, {"étoken=token=bar", "étoken=token=[REDACTED]"}, {"bearer ıİſK", "Bearer [REDACTED]"}, {"ébearer xyz", "ébearer xyz"}, {"beareré xyz", "beareré xyz"},
		{"bearer\u0085xyzé", "Bearer [REDACTED]é"}, {"bearer xyz中", "Bearer [REDACTED]中"},
		{"?token=xyzé&x=1", "?token=[REDACTED]"}, {"?étoken=x", "?étoken=x"}, {"?tokené=x", "?tokené=x"},
		{"é?key=x中", "é?key=[REDACTED]"}, {"?ſig=x", "?ſig=[REDACTED]"}, {"?sıgnature=x", "?sıgnature=[REDACTED]"},
	} {
		require.Equal(t, tt.want, RedactFailureText(tt.in), tt.in)
	}
	for _, secret := range []string{"github_pat_" + strings.Repeat("a", 20), "ghp_" + strings.Repeat("a", 20), "gho_" + strings.Repeat("a", 20), "ghu_" + strings.Repeat("a", 20), "ghs_" + strings.Repeat("a", 20), "ghr_" + strings.Repeat("a", 20), "sk-" + strings.Repeat("a", 20), "AKIA" + strings.Repeat("A", 16)} {
		for _, tt := range []struct {
			left, right string
			yes         bool
		}{{"", "", true}, {"é", "中", true}, {"中", "é", true}, {"1", "", false}, {"", "1", false}} {
			want := tt.left + secret + tt.right
			if tt.yes {
				want = tt.left + "[REDACTED]" + tt.right
			}
			if tt.right == "1" && !strings.HasPrefix(secret, "AKIA") {
				want = "[REDACTED]"
			}
			require.Equal(t, want, RedactFailureText(tt.left+secret+tt.right))
		}
	}
	for _, v := range []any{nil, false, 0, big.NewInt(0), ""} {
		require.Equal(t, "", RedactFailureText(v))
	}
	require.Equal(t, "hello", RedactFailureText("\x00\u001chello\u0085"))
	require.Equal(t, strings.Repeat("中", 500)+"…", RedactFailureText(strings.Repeat("中", 501)))
	items := make([]*pyjson.Object, 9)
	for i := range items {
		items[i] = pyjson.O("n", big.NewInt(1), "float", 1.5, "b", false, "nil", nil, "v", "token=x")
	}
	out := RedactFailureEvidence(items)
	require.Len(t, out, 8)
	require.True(t, pyjson.Equal(big.NewInt(1), out[0].Get("n")))
	require.Equal(t, 1.5, out[0].Get("float"))
	require.Equal(t, false, out[0].Get("b"))
	require.Nil(t, out[0].Get("nil"))
	require.Equal(t, "token=[REDACTED]", out[0].Get("v"))
}

// fetch_required_checks / _parse_pr_checks_result / _bind_required_checks.
func TestRequiredChecks(t *testing.T) {
	for _, code := range []int{0, 1, 8} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, checkArgs(true), code, rawCheck("pass"), "")
			checks, e := c.FetchRequiredChecks("o/r", 45, rollup(), "abc")
			require.NoError(t, e)
			require.Len(t, checks, 1)
			require.Empty(t, checks[0].Evidence)
		})
	}
	for _, first := range []Result{{Code: 1, Err: "NO REQUIRED CHECKS REPORTED on branch"}, {Out: "[]"}} {
		c, g, _ := client(t)
		expect(g, checkArgs(true), first.Code, first.Out, first.Err)
		expect(g, checkArgs(false), 8, rawCheck("pending"), "")
		checks, e := c.FetchRequiredChecks("o/r", 45, rollup(), "abc")
		require.NoError(t, e)
		require.Equal(t, "pending", checks[0].Bucket)
	}
	c, g, _ := client(t)
	expect(g, checkArgs(true), 1, "", "no required checks reported")
	expect(g, checkArgs(false), 1, "", "no checks reported")
	checks, e := c.FetchRequiredChecks("o/r", 45, nil, "abc")
	require.NoError(t, e)
	require.Empty(t, checks)
	for _, bucket := range []string{"fail", "cancel"} {
		t.Run(bucket, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, checkArgs(true), 1, rawCheck(bucket), "")
			expect(g, runArgs, 0, view("in_progress"), "")
			expect(g, []string{"gh", "api", "repos/o/r/check-runs/2/annotations"}, 0, `[{"annotation_level":"warning","message":"ignore"},{"annotation_level":"failure","path":"test.py","start_line":4,"message":"font missing token=x"}]`, "")
			checks, e := c.FetchRequiredChecks("o/r", 45, rollup(), "abc")
			require.NoError(t, e)
			require.Equal(t, "CI", checks[0].Workflow)
			require.Len(t, checks[0].Evidence, 2)
			require.Equal(t, "font missing token=[REDACTED]", checks[0].Evidence[1].Get("message"))
		})
	}
	// _bind_required_checks rejects observations from another head-bound rollup.
	c, g, _ = client(t)
	expect(g, checkArgs(true), 1, rawCheck("fail"), "")
	_, e = c.FetchRequiredChecks("o/r", 45, nil, "abc")
	require.EqualError(t, e, "required check 'test' / '"+jobURL+"' does not match the head-bound status rollup")
	class(t, e, "RuntimeError")
	for _, tt := range []struct {
		code              int
		out, stderr, want string
	}{{2, "", "token=x", "gh pr checks failed (exit 2): token=[REDACTED]"}, {0, "{}", "", "gh pr checks JSON was not an array"}, {0, "[1]", "", "gh pr checks contained a non-object entry"}, {0, `[{"name":"x"}]`, "", "required check is missing name/link or has an unknown bucket"}, {0, rawCheck("unknown"), "", "required check is missing name/link or has an unknown bucket"}} {
		c, g, _ := client(t)
		expect(g, checkArgs(true), tt.code, tt.out, tt.stderr)
		_, e := c.FetchRequiredChecks("o/r", 45, nil, "abc")
		require.EqualError(t, e, tt.want)
	}
}

// _fetch_actions_job_observation: exact states and reason strings.
func TestActionsObservations(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		code      int
		state     ObservationState
		reason    string
	}{
		{"completed", view("completed"), 0, AssociatedComplete, ""},
		{"transport", "", 1, TransientUnavailable, "gh run view failed (exit 1): token=[REDACTED]"},
		{"shape", "[]", 0, Invalid, "gh run view JSON was not an object"},
		{"missing status", `{}`, 0, Invalid, "gh run view returned invalid status None"},
		{"null status", `{"status":null}`, 0, Invalid, "gh run view returned invalid status None"},
		{"unknown status", view("mystery"), 0, Invalid, "gh run view returned invalid status 'mystery'"},
		{"joined statuses", view("queued|in_progress"), 0, Invalid, "gh run view returned invalid status 'queued|in_progress'"},
		{"run id", strings.Replace(view("completed"), `"databaseId":1`, `"databaseId":null`, 1), 0, Invalid, "gh run view returned an invalid run id"},
		{"wrong head", strings.Replace(view("completed"), "abc", "def", 1), 0, Invalid, "Actions run id or head SHA does not match the observed PR"},
		{"wrong run", strings.Replace(view("completed"), `"databaseId":1`, `"databaseId":9`, 1), 0, Invalid, "Actions run id or head SHA does not match the observed PR"},
		{"wrong job", strings.Replace(view("completed"), `"databaseId":2`, `"databaseId":3`, 1), 0, Invalid, "Actions job id is missing from the observed run"},
		{"wrong url", strings.Replace(view("completed"), jobURL, jobURL+"/extra", 1), 0, Invalid, "Actions job URL does not match the observed check"},
		{"jobs shape", `{"status":"completed","databaseId":1,"headSha":"abc","jobs":{}}`, 0, Invalid, "gh run view jobs was not an array"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, runArgs, tt.code, tt.raw, "token=x")
			o, e := c.FetchActionsJobObservation("o/r", jobURL, "abc")
			require.NoError(t, e)
			require.Equal(t, tt.state, o.State)
			require.Equal(t, tt.reason, o.Reason)
		})
	}
	for _, status := range []string{"queued", "in_progress", "waiting", "requested", "pending"} {
		c, g, _ := client(t)
		expect(g, runArgs, 0, view(status), "")
		o, e := c.LiveValidateCIRetry("o/r", 45, "abc", RequiredCheck{Name: "test", URL: jobURL})
		require.NoError(t, e)
		require.Equal(t, AssociatedIncomplete, o.State)
	}
	for _, kind := range []string{"FileNotFoundError", "UnicodeDecodeError"} {
		c, g, _ := client(t)
		g.EXPECT().Run(runArgs).Return(Result{}, &reviewprotocol.Error{Class: kind, Message: "bad"}).Once()
		o, e := c.FetchActionsJobObservation("o/r", jobURL, "abc")
		if kind == "UnicodeDecodeError" {
			class(t, e, kind)
		} else {
			require.NoError(t, e)
			require.Equal(t, "GitHub CLI unavailable: FileNotFoundError: bad", o.Reason)
		}
	}
}

// live_validate_ci_retry / live_retry_ci: exact head guard, argv and WARN text.
func TestRetry(t *testing.T) {
	for _, head := range []string{"abc", "def", ""} {
		t.Run("head "+head, func(t *testing.T) {
			c, g, b := client(t)
			expect(g, runArgs, 0, view("completed"), "")
			expect(g, headArgs, 0, fmt.Sprintf(`{"headRefOid":%q}`, head), "")
			o, e := c.LiveValidateCIRetry("o/r", 45, "abc", RequiredCheck{Name: "test", URL: jobURL})
			require.NoError(t, e)
			if head == "abc" {
				expect(g, []string{"gh", "run", "rerun", "1", "--failed", "--repo", "o/r"}, 0, "", "")
				ok, e := c.LiveRetryCI("o/r", RequiredCheck{URL: jobURL}, o)
				require.NoError(t, e)
				require.True(t, ok)
				require.Empty(t, b.String())
			} else {
				require.Equal(t, HeadAdvanced, o.State)
				shown := head
				if shown == "" {
					shown = "(missing)"
				}
				require.Equal(t, "WARN: cannot retry required check 'test': PR head changed from abc to "+shown+"\n", b.String())
				require.Equal(t, "PR head changed after the Actions run observation", o.Reason)
			}
		})
	}
	c, g, b := client(t)
	expect(g, []string{"gh", "run", "rerun", "1", "--failed", "--repo", "o/r"}, 1, "", "token=x")
	ok, e := c.LiveRetryCI("o/r", RequiredCheck{URL: jobURL}, ActionsJobObservation{Target: &ActionsJobRef{RunID: "1"}})
	require.NoError(t, e)
	require.False(t, ok)
	require.Equal(t, "WARN: gh run rerun failed for "+jobURL+": token=[REDACTED]\n", b.String())
}

func TestIdentityAndHead(t *testing.T) {
	// fetch_authenticated_github_login and fetch_pr_head_sha exact argv/messages.
	for _, tt := range []struct {
		raw       string
		code      int
		want, err string
	}{{`{"login":" user "}`, 0, "user", ""}, {`{}`, 0, "", "gh api authenticated-user response has no login"}, {`[]`, 0, "", "gh api authenticated-user response has no login"}, {`{"login":1}`, 0, "", "gh api authenticated-user response has no login"}, {"", 2, "", "gh api could not identify the authenticated GitHub actor (exit 2): failed"}} {
		c, g, _ := client(t)
		expect(g, []string{"gh", "api", "user"}, tt.code, tt.raw, " failed ")
		v, e := c.FetchAuthenticatedGitHubLogin()
		if tt.err != "" {
			require.EqualError(t, e, tt.err)
		} else {
			require.NoError(t, e)
			require.Equal(t, tt.want, v)
		}
	}
	for _, tt := range []struct {
		raw       string
		code      int
		want, err string
	}{{`{"headRefOid":"abc"}`, 0, "abc", ""}, {`{}`, 0, "", ""}, {`[]`, 0, "", "PR headRefOid re-read JSON was not an object"}, {"", 2, "", "could not re-read PR headRefOid after required checks (exit 2): token=[REDACTED]"}} {
		c, g, _ := client(t)
		expect(g, headArgs, tt.code, tt.raw, "token=x")
		v, e := c.FetchPRHeadSHA("o/r", 45)
		if tt.err != "" {
			require.EqualError(t, e, tt.err)
		} else {
			require.NoError(t, e)
			require.Equal(t, tt.want, v)
		}
	}
}

// _gh_api_json / _gh_api_pages: exact argv and error messages.
func TestAPIJSONAndPages(t *testing.T) {
	c, g, _ := client(t)
	expect(g, []string{"gh", "api", "--paginate", "--slurp", "endpoint"}, 0, `[[{"id":1}],[{"id":2}]]`, "")
	pages, e := c.APIPages("endpoint", "read pages")
	require.NoError(t, e)
	require.Len(t, pages, 2)
	require.True(t, pyjson.Equal(big.NewInt(2), pages[1].([]any)[0].(*pyjson.Object).Get("id"))) // _gh_api_pages preserves the outer pages for each consumer to flatten.
	for _, tt := range []struct {
		raw  string
		code int
		want string
	}{{"", 2, "read pages failed (exit 2): failed"}, {`{}`, 0, "read pages returned dict, expected --slurp's outer array of pages"}, {`null`, 0, "read pages returned NoneType, expected --slurp's outer array of pages"}, {`1`, 0, "read pages returned int, expected --slurp's outer array of pages"}} {
		c, g, _ := client(t)
		expect(g, []string{"gh", "api", "--paginate", "--slurp", "endpoint"}, tt.code, tt.raw, " failed ")
		_, e := c.APIPages("endpoint", "read pages")
		require.EqualError(t, e, tt.want)
	}
	c, g, _ = client(t)
	expect(g, []string{"gh", "api", "x"}, 0, `{"n":NaN,"k":1,"k":2}`, "")
	v, e := c.APIJSON([]string{"gh", "api", "x"}, "read")
	require.NoError(t, e)
	require.True(t, pyjson.Equal(big.NewInt(2), v.(*pyjson.Object).Get("k")))
}

func TestDecodeFailures(t *testing.T) {
	// Prefixes surrounding JSONDecodeError messages are literal Python parity;
	// decoder-specific exception text is free under parent #204 rule 4.
	for _, tt := range []struct {
		name   string
		args   []string
		prefix string
		invoke func(*Client) error
	}{
		{"login", []string{"gh", "api", "user"}, "gh api returned malformed authenticated-user JSON: ", func(c *Client) error { _, e := c.FetchAuthenticatedGitHubLogin(); return e }},
		{"head", headArgs, "PR headRefOid re-read returned malformed JSON: ", func(c *Client) error { _, e := c.FetchPRHeadSHA("o/r", 45); return e }},
		{"checks", checkArgs(true), "gh pr checks returned malformed JSON: ", func(c *Client) error { _, e := c.FetchRequiredChecks("o/r", 45, nil, "abc"); return e }},
		{"api", []string{"gh", "api", "x"}, "read returned unparseable JSON: ", func(c *Client) error { _, e := c.APIJSON([]string{"gh", "api", "x"}, "read"); return e }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, raw := range []string{"{", string([]byte{0xff}), strings.Repeat("1", 4301)} {
				c, g, _ := client(t)
				expect(g, tt.args, 0, raw, "")
				e := tt.invoke(c)
				switch raw {
				case "{":
					class(t, e, "RuntimeError")
					require.True(t, strings.HasPrefix(e.Error(), tt.prefix), e)
				case string([]byte{0xff}):
					class(t, e, "UnicodeDecodeError")
				default:
					class(t, e, "ValueError")
				}
			}
		})
	}
	c, g, _ := client(t)
	expect(g, runArgs, 0, "{", "")
	o, e := c.FetchActionsJobObservation("o/r", jobURL, "abc")
	require.NoError(t, e)
	require.Equal(t, TransientUnavailable, o.State)
	require.True(t, strings.HasPrefix(o.Reason, "gh run view returned malformed JSON: "))
	for _, tt := range []struct {
		args   []string
		invoke func(*Client) error
	}{
		{[]string{"gh", "api", "user"}, func(c *Client) error { _, e := c.FetchAuthenticatedGitHubLogin(); return e }},
		{headArgs, func(c *Client) error { _, e := c.FetchPRHeadSHA("o/r", 45); return e }},
		{checkArgs(true), func(c *Client) error { _, e := c.FetchRequiredChecks("o/r", 45, nil, "abc"); return e }},
		{[]string{"gh", "api", "x"}, func(c *Client) error { _, e := c.APIJSON([]string{"gh", "api", "x"}, "read"); return e }},
	} {
		c, g, _ := client(t)
		sentinel := reviewprotocol.NewError(reviewprotocol.ClassFileNotFoundError, "missing")
		g.EXPECT().Run(tt.args).Return(Result{}, sentinel).Once()
		require.Same(t, sentinel, tt.invoke(c))
	}
}

func TestRetryWarnings(t *testing.T) {
	// live_validate_ci_retry: WARN lines and state preserve target/run status.
	c, _, b := client(t)
	o, e := c.LiveValidateCIRetry("o/r", 45, "abc", RequiredCheck{Name: "test", URL: "foreign"})
	require.NoError(t, e)
	require.Equal(t, Invalid, o.State)
	require.Equal(t, "WARN: cannot retry required check 'test': invalid Actions job URL or missing expected head SHA (foreign)\n", b.String())
	c, g, b := client(t)
	expect(g, runArgs, 2, "", "token=x")
	o, e = c.LiveValidateCIRetry("o/r", 45, "abc", RequiredCheck{Name: "test", URL: jobURL})
	require.NoError(t, e)
	require.Equal(t, TransientUnavailable, o.State)
	require.Equal(t, "WARN: required-check retry validation is temporarily unavailable for 'test': gh run view failed (exit 2): token=[REDACTED]\n", b.String())
	c, g, b = client(t)
	expect(g, runArgs, 0, view("completed"), "")
	expect(g, headArgs, 2, "", "token=x")
	o, e = c.LiveValidateCIRetry("o/r", 45, "abc", RequiredCheck{Name: "test", URL: jobURL})
	require.NoError(t, e)
	require.Equal(t, TransientUnavailable, o.State)
	require.Equal(t, "completed", o.RunStatus)
	require.Equal(t, &ActionsJobRef{RunID: "1", JobID: "2"}, o.Target)
	require.Equal(t, "could not re-read PR headRefOid after required checks (exit 2): token=[REDACTED]", o.Reason)
	require.Equal(t, "WARN: cannot retry required check 'test': could not re-read PR headRefOid after required checks (exit 2): token=[REDACTED]\n", b.String())
	for _, kind := range []string{"FileNotFoundError", "UnicodeDecodeError"} {
		c, g, _ := client(t)
		expect(g, runArgs, 0, view("completed"), "")
		sentinel := reviewprotocol.NewError(reviewprotocol.Class(kind), "bad")
		g.EXPECT().Run(headArgs).Return(Result{}, sentinel).Once()
		_, e := c.LiveValidateCIRetry("o/r", 45, "abc", RequiredCheck{URL: jobURL})
		require.Same(t, sentinel, e)
	}
}

func TestAnnotationFailuresAndBounds(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		code      int
	}{{"transport", "", 2}, {"malformed", "{", 0}, {"shape", "{}", 0}, {"empty", "", 0}, {"skip", `[1,{"annotation_level":"warning","message":"ignore"}]`, 0}} {
		t.Run(tt.name, func(t *testing.T) {
			c, g, _ := client(t)
			expect(g, runArgs, 0, view("completed"), "")
			expect(g, []string{"gh", "api", "repos/o/r/check-runs/2/annotations"}, tt.code, tt.raw, "")
			evidence, e := c.FetchCheckFailureEvidence("o/r", pyjson.O("link", jobURL, "description", "description token=x"), "abc")
			require.NoError(t, e)
			require.Len(t, evidence, 1)
			require.Equal(t, "description token=[REDACTED]", evidence[0].Get("message"))
		})
	}
	c, g, _ := client(t)
	expect(g, runArgs, 0, strings.Replace(view("completed"), "abc", "def", 1), "")
	evidence, e := c.FetchCheckFailureEvidence("o/r", pyjson.O("link", jobURL), "abc")
	require.NoError(t, e)
	require.Empty(t, evidence)
	c, g, _ = client(t)
	expect(g, runArgs, 0, view("completed"), "")
	annotations := []any{}
	for range 12 {
		annotations = append(annotations, pyjson.O("annotation_level", "ERROR", "path", strings.Repeat("中", 161), "start_line", false, "message", strings.Repeat("中", 501)))
	}
	raw, e := pyjson.Encode(annotations, pyjson.Unicode)
	require.NoError(t, e)
	expect(g, []string{"gh", "api", "repos/o/r/check-runs/2/annotations"}, 0, string(raw), "")
	evidence, e = c.FetchCheckFailureEvidence("o/r", pyjson.O("link", jobURL, "description", "first"), "abc")
	require.NoError(t, e)
	require.Len(t, evidence, 8)
	require.Equal(t, strings.Repeat("中", 160)+"…", evidence[1].Get("path"))
	require.Equal(t, strings.Repeat("中", 500)+"…", evidence[1].Get("message"))
	require.Equal(t, false, evidence[1].Get("line"))
}

func TestPythonIntAssociation(t *testing.T) {
	for _, tt := range []struct{ raw, id, errClass string }{{`" +٠_١ "`, "1", ""}, {`1.9`, "1", ""}, {`true`, "1", ""}, {`false`, "0", ""}, {`-1.9`, "-1", ""}, {`"𝟙"`, "1", ""}, {`"1__0"`, "", "ValueError"}, {`"𑷠"`, "", "ValueError"}, {`"_1"`, "", "ValueError"}, {`"1_"`, "", "ValueError"}, {`"+"`, "", "ValueError"}, {`[]`, "", "TypeError"}, {`null`, "", "TypeError"}, {`NaN`, "", "ValueError"}, {`Infinity`, "", "OverflowError"}} {
		t.Run(tt.raw, func(t *testing.T) {
			v, e := decode(tt.raw, "null")
			require.NoError(t, e)
			id, e := pyint.String(v)
			if tt.errClass != "" {
				class(t, e, tt.errClass)
			} else {
				require.NoError(t, e)
				require.Equal(t, tt.id, id)
			}
		})
	}
	c, g, _ := client(t)
	expect(g, runArgs, 0, strings.Replace(view("completed"), `"databaseId":1`, `"databaseId":Infinity`, 1), "")
	_, e := c.FetchActionsJobObservation("o/r", jobURL, "abc")
	class(t, e, "OverflowError")
	c, g, _ = client(t)
	expect(g, runArgs, 0, `{"status":"completed","databaseId":"١","headSha":"ABC","jobs":[null,{"databaseId":null},{"databaseId":"٢","url":"`+jobURL+`"}]}`, "")
	o, e := c.FetchActionsJobObservation("o/r", jobURL, "abc")
	require.NoError(t, e)
	require.Equal(t, AssociatedComplete, o.State)
}

func TestBindingPythonReprAndBoundedURL(t *testing.T) {
	c, g, _ := client(t)
	expect(g, checkArgs(true), 0, `[{"name":"a'b","link":"url","bucket":"pass"}]`, "")
	_, e := c.FetchRequiredChecks("o/r", 45, nil, "abc")
	require.EqualError(t, e, `required check "a'b" / 'url' does not match the head-bound status rollup`)
	c, g, _ = client(t)
	url := "https://example/" + strings.Repeat("中", 2001)
	data, e := pyjson.Encode([]any{pyjson.O("name", "test", "link", url, "bucket", "skipping")}, pyjson.Unicode)
	require.NoError(t, e)
	expect(g, checkArgs(true), 0, string(data), "")
	checks, e := c.FetchRequiredChecks("o/r", 45, []any{nil, pyjson.O("name", "test", "detailsUrl", url)}, "abc")
	require.NoError(t, e)
	require.Len(t, []rune(checks[0].URL), 2001)
	c, g, _ = client(t)
	expect(g, checkArgs(true), 0, "[]", "")
	expect(g, checkArgs(false), 0, "[]", "")
	checks, e = c.FetchRequiredChecks("o/r", 45, nil, "abc")
	require.NoError(t, e)
	require.Empty(t, checks)
}

func TestRedactionURLKeywords(t *testing.T) {
	for _, key := range []string{"token", "secret", "key", "password", "signature", "sig"} {
		for _, pair := range [][2]string{{"é", ""}, {"", "é"}, {"中", "中"}} {
			in := "?" + pair[0] + key + pair[1] + "=value"
			require.Equal(t, in, RedactFailureText(in))
		}
		require.Equal(t, "é?"+key+"=[REDACTED]", RedactFailureText("é?"+key+"=value中"))
		require.Equal(t, "中?"+key+"=[REDACTED]", RedactFailureText("中?"+key+"=valueé"))
	}
	for _, tt := range []struct{ in, want string }{{"beareré value", "beareré value"}, {"中bearer value", "中bearer value"}, {"bearer中 value", "bearer中 value"}, {"token =a,b", "token =[REDACTED],b"}, {"token=a;next", "token=[REDACTED];next"}, {"xsk-" + strings.Repeat("a", 20) + "-sk-" + strings.Repeat("b", 20), "xsk-" + strings.Repeat("a", 20) + "-[REDACTED]"}} {
		require.Equal(t, tt.want, RedactFailureText(tt.in), tt.in)
	}
}
