// Package prwatcher contains the offline port of the Python PR watcher.
package prwatcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/prwatcher/internal/pyint"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"golang.org/x/text/unicode/norm"
)

type Result struct {
	Out, Err string
	Code     int
}

// GitHub uses the watcher's unbounded, strict text runner, not gh.Run's timeout
// and REST fallback. Arguments include the executable, as in Python's _run.
type GitHub interface {
	Run([]string) (Result, error)
}
type Runner struct {
	Environment []string
	Context     context.Context
}

func (runner Runner) Run(args []string) (Result, error) {
	ctx := runner.Context
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := runtimeenv.Command(ctx, runner.Environment, args[0], args[1:]...)
	if ctx.Done() != nil {
		cmd.WaitDelay = time.Second
	}
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err := cmd.Run()
	r := Result{Out: out.String(), Err: stderr.String()}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return Result{}, reviewprotocol.NewError(reviewprotocol.ClassFileNotFoundError, err.Error())
		}
		r.Code = exit.ExitCode()
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			r.Code = -int(status.Signal())
		}
	}
	if !utf8.ValidString(r.Out) || !utf8.ValidString(r.Err) {
		return Result{}, reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "gh output is not UTF-8")
	}
	normalize := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n") }
	r.Out = normalize(r.Out)
	r.Err = normalize(r.Err)
	return r, nil
}

// NewClientWithEnvironment uses the resolved child environment for GitHub calls.
func NewClientWithEnvironment(env runtimeenv.Environment, stderr io.Writer) *Client {
	lookup := func(key string) string {
		value, _ := env.ChildLookup(key)
		return value
	}
	return &Client{GitHub: Runner{Environment: env.Child(), Context: env.CommandContext()}, LookupEnv: lookup, Stderr: stderr}
}

type Client struct {
	GitHub    GitHub
	LookupEnv func(string) string
	Stderr    io.Writer
}

func runtimeError(format string, args ...any) error {
	return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf(format, args...))
}
func text(v any) string {
	if !pyjson.Truthy(v) {
		return ""
	}
	return pyjson.Str(v)
}
func decode(s, empty string) (any, error) {
	if !utf8.ValidString(s) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "gh output is not UTF-8")
	}
	if s == "" {
		s = empty
	}
	v, e := pyjson.DecodeWithOptions([]byte(s), pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
	if e != nil {
		class := reviewprotocol.ClassJSONDecodeError
		if strings.Contains(e.Error(), "integer exceeds Python digit limit") {
			class = reviewprotocol.ClassValueError
		}
		return nil, reviewprotocol.NewError(class, e.Error())
	}
	return v, nil
}
func (c *Client) warn(format string, args ...any) {
	w := c.Stderr
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintf(w, format+"\n", args...)
}
func (c *Client) host() string {
	v := ""
	if c.LookupEnv != nil {
		v = c.LookupEnv("GH_HOST")
	} else {
		v = os.Getenv("GH_HOST")
	}
	if v == "" {
		v = "github.com"
	}
	return pytext.Lower(pytext.Strip(v))
}

func (c *Client) FetchAuthenticatedGitHubLogin() (string, error) {
	r, e := c.GitHub.Run([]string{"gh", "api", "user"})
	if e != nil {
		return "", e
	}
	if r.Code != 0 {
		return "", runtimeError("gh api could not identify the authenticated GitHub actor (exit %d): %s", r.Code, pytext.Strip(r.Err))
	}
	v, e := decode(r.Out, "{}")
	if reviewprotocol.IsClass(e, reviewprotocol.ClassJSONDecodeError) {
		return "", runtimeError("gh api returned malformed authenticated-user JSON: %s", e)
	}
	if e != nil {
		return "", e
	}
	o, ok := v.(*pyjson.Object)
	if ok {
		if login, ok := o.Get("login").(string); ok && pytext.Strip(login) != "" {
			return pytext.Strip(login), nil
		}
	}
	return "", runtimeError("gh api authenticated-user response has no login")
}

func (c *Client) APIJSON(argv []string, what string) (any, error) {
	r, e := c.GitHub.Run(argv)
	if e != nil {
		return nil, e
	}
	if r.Code != 0 {
		return nil, runtimeError("%s failed (exit %d): %s", what, r.Code, pytext.Strip(r.Err))
	}
	v, e := decode(r.Out, "null")
	if reviewprotocol.IsClass(e, reviewprotocol.ClassJSONDecodeError) {
		return nil, runtimeError("%s returned unparseable JSON: %s", what, e)
	}
	return v, e
}

// APIPages preserves --slurp's outer array; consumers decide how pages flatten.
func (c *Client) APIPages(url, what string) ([]any, error) {
	v, e := c.APIJSON([]string{"gh", "api", "--paginate", "--slurp", url}, what)
	if e != nil {
		return nil, e
	}
	pages, ok := v.([]any)
	if !ok {
		return nil, runtimeError("%s returned %s, expected --slurp's outer array of pages", what, pythonType(v))
	}
	return pages, nil
}
func pythonType(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case *pyjson.Object:
		return "dict"
	case []any:
		return "list"
	case string:
		return "str"
	case bool:
		return "bool"
	case *big.Int:
		return "int"
	case float64:
		return "float"
	}
	return fmt.Sprintf("%T", v)
}

type ActionsJobRef struct{ RunID, JobID string }
type ObservationState string

const (
	Invalid                               ObservationState = "invalid"
	AssociatedIncomplete                  ObservationState = "associated_incomplete"
	AssociatedComplete                    ObservationState = "associated_complete"
	TransientUnavailable                  ObservationState = "transient_unavailable"
	HeadAdvanced                          ObservationState = "head_advanced"
	CIRetryValidationMaxTransientFailures                  = 3
)

type ActionsJobObservation struct {
	State     ObservationState
	Target    *ActionsJobRef
	RunStatus string
	Reason    string
}

func (o ActionsJobObservation) Complete() bool { return o.State == AssociatedComplete }
func (o ActionsJobObservation) Associated() bool {
	return o.Complete() || o.State == AssociatedIncomplete
}

// ActionsJobRef follows urlsplit rather than net/url: remove embedded ASCII
// tabs/newlines, preserve authority and percent escapes, permit empty ? and #.
func (c *Client) ActionsJobRef(url, repo string) *ActionsJobRef {
	url = strings.TrimLeftFunc(url, func(r rune) bool { return r <= 0x20 })
	url = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(url)
	scheme, rest, ok := strings.Cut(url, ":")
	if !ok || pytext.Lower(scheme) != "https" || !strings.HasPrefix(rest, "//") {
		return nil
	}
	rest = rest[2:]
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	netloc := rest[:end]
	path := rest[end:]
	if !validAuthority(netloc) || strings.Contains(netloc, "@") || pytext.Lower(netloc) != c.host() {
		return nil
	}
	if i := strings.IndexByte(path, '#'); i >= 0 {
		if path[i+1:] != "" {
			return nil
		}
		path = path[:i]
	}
	if i := strings.IndexByte(path, '?'); i >= 0 {
		if path[i+1:] != "" {
			return nil
		}
		path = path[:i]
	}
	parts := strings.Split(path, "/")
	rp := strings.Split(strings.Trim(repo, "/"), "/")
	if len(rp) != 2 || len(parts) != 8 || parts[0] != "" || pytext.Fold(parts[1]) != pytext.Fold(rp[0]) || pytext.Fold(parts[2]) != pytext.Fold(rp[1]) || parts[3] != "actions" || parts[4] != "runs" || parts[6] != "job" || !positiveID(parts[5]) || !positiveID(parts[7]) {
		return nil
	}
	return &ActionsJobRef{parts[5], parts[7]}
}

// ActionsRunID is the run grouping used by the CI retry episode consumer.
// An empty result represents Python's None for an invalid job URL.
func (c *Client) ActionsRunID(url, repo string) string {
	if target := c.ActionsJobRef(url, repo); target != nil {
		return target.RunID
	}
	return ""
}

// urlsplit validates bracketed hosts and rejects delimiters introduced by NFKC,
// even though association compares the unchanged netloc rather than hostname.
func validAuthority(s string) bool {
	if strings.ContainsAny(s, "[]") {
		open, close := strings.IndexByte(s, '['), strings.IndexByte(s, ']')
		if open != 0 || close < open || close+1 < len(s) && s[close+1] != ':' {
			return false
		}
		host := s[open+1 : close]
		if strings.HasPrefix(host, "v") {
			version, address, ok := strings.Cut(host[1:], ".")
			if !ok || version == "" || address == "" || strings.Trim(version, "0123456789abcdefABCDEF") != "" {
				return false
			}
		} else {
			ip, e := netip.ParseAddr(host)
			if e != nil || !ip.Is6() {
				return false
			}
		}
	}
	stripped := strings.NewReplacer("@", "", ":", "", "#", "", "?", "").Replace(s)
	normalized := norm.NFKC.String(stripped)
	return normalized == stripped || !strings.ContainsAny(normalized, "/?#@:")
}

func positiveID(s string) bool {
	return len(s) > 0 && s[0] >= '1' && s[0] <= '9' && strings.Trim(s, "0123456789") == ""
}

func knownStatus(status string) bool {
	switch status {
	case "queued", "in_progress", "waiting", "requested", "pending", "completed":
		return true
	}
	return false
}

func (c *Client) FetchActionsJobObservation(repo, url, head string) (ActionsJobObservation, error) {
	target := c.ActionsJobRef(url, repo)
	o := ActionsJobObservation{State: Invalid, Target: target}
	invalid := func(reason string) (ActionsJobObservation, error) { o.Reason = reason; return o, nil }
	transient := func(reason string) (ActionsJobObservation, error) {
		o.State = TransientUnavailable
		o.Reason = reason
		return o, nil
	}
	if target == nil || head == "" {
		return invalid("invalid Actions job URL or missing expected head SHA")
	}
	r, e := c.GitHub.Run([]string{"gh", "run", "view", target.RunID, "--repo", repo, "--json", "databaseId,headSha,status,jobs"})
	if reviewprotocol.IsClass(e, reviewprotocol.ClassFileNotFoundError) {
		return transient("GitHub CLI unavailable: FileNotFoundError: " + e.Error())
	}
	if e != nil {
		return o, e
	}
	if r.Code != 0 {
		return transient(fmt.Sprintf("gh run view failed (exit %d): %s", r.Code, RedactFailureText(r.Err)))
	}
	v, e := decode(r.Out, "{}")
	if reviewprotocol.IsClass(e, reviewprotocol.ClassJSONDecodeError) {
		return transient("gh run view returned malformed JSON: " + e.Error())
	}
	if e != nil {
		return o, e
	}
	data, ok := v.(*pyjson.Object)
	if !ok {
		return invalid("gh run view JSON was not an object")
	}
	status, ok := data.Get("status").(string)
	if !ok || !knownStatus(status) {
		return invalid("gh run view returned invalid status " + pyjson.Repr(data.Get("status")))
	}
	runID, e := pyint.String(data.Get("databaseId"))
	if reviewprotocol.IsClass(e, reviewprotocol.ClassTypeError, reviewprotocol.ClassValueError) {
		return invalid("gh run view returned an invalid run id")
	}
	if e != nil {
		return o, e
	}
	if runID != target.RunID || pytext.Fold(text(data.Get("headSha"))) != pytext.Fold(head) {
		return invalid("Actions run id or head SHA does not match the observed PR")
	}
	jobs, ok := data.Get("jobs").([]any)
	if !ok {
		return invalid("gh run view jobs was not an array")
	}
	for _, v := range jobs {
		job, ok := v.(*pyjson.Object)
		if !ok {
			continue
		}
		id, e := pyint.String(job.Get("databaseId"))
		if reviewprotocol.IsClass(e, reviewprotocol.ClassTypeError, reviewprotocol.ClassValueError) {
			continue
		}
		if e != nil {
			return o, e
		}
		if id != target.JobID {
			continue
		}
		ref := c.ActionsJobRef(text(job.Get("url")), repo)
		if ref == nil || *ref != *target {
			return invalid("Actions job URL does not match the observed check")
		}
		o.State = AssociatedIncomplete
		if status == "completed" {
			o.State = AssociatedComplete
		}
		o.RunStatus = status
		return o, nil
	}
	return invalid("Actions job id is missing from the observed run")
}

func (c *Client) FetchCheckFailureEvidence(repo string, check *pyjson.Object, head string) ([]*pyjson.Object, error) {
	evidence := []*pyjson.Object{}
	description := RedactFailureText(check.Get("description"))
	if description != "" {
		evidence = append(evidence, pyjson.O("source", "check", "message", description))
	}
	o, e := c.FetchActionsJobObservation(repo, text(check.Get("link")), head)
	if e != nil {
		return nil, e
	}
	if !o.Associated() {
		return evidence, nil
	}
	r, e := c.GitHub.Run([]string{"gh", "api", "repos/" + repo + "/check-runs/" + o.Target.JobID + "/annotations"})
	if e != nil {
		return nil, e
	}
	if r.Code != 0 {
		return evidence, nil
	}
	v, e := decode(r.Out, "[]")
	if reviewprotocol.IsClass(e, reviewprotocol.ClassJSONDecodeError) {
		return evidence, nil
	}
	if e != nil {
		return nil, e
	}
	annotations, ok := v.([]any)
	if !ok {
		return evidence, nil
	}
	for _, v := range annotations {
		a, ok := v.(*pyjson.Object)
		if !ok {
			continue
		}
		level := pytext.Lower(text(a.Get("annotation_level")))
		if level != "failure" && level != "error" {
			continue
		}
		evidence = append(evidence, pyjson.O("source", "annotation", "level", level, "path", redactText(a.Get("path"), 160), "line", a.Get("start_line"), "message", RedactFailureText(a.Get("message"))))
		if len(evidence) >= 8 {
			break
		}
	}
	return RedactFailureEvidence(evidence), nil
}
func parseChecks(r Result) ([]any, error) {
	if r.Code != 0 && r.Code != 1 && r.Code != 8 {
		return nil, runtimeError("gh pr checks failed (exit %d): %s", r.Code, RedactFailureText(r.Err))
	}
	v, e := decode(r.Out, "[]")
	if reviewprotocol.IsClass(e, reviewprotocol.ClassJSONDecodeError) {
		return nil, runtimeError("gh pr checks returned malformed JSON: %s", e)
	}
	if e != nil {
		return nil, e
	}
	raw, ok := v.([]any)
	if !ok {
		return nil, runtimeError("gh pr checks JSON was not an array")
	}
	return raw, nil
}
func (c *Client) FetchRequiredChecks(repo string, pr int, rollup any, head string) ([]RequiredCheck, error) {
	checks, _, err := c.fetchRequiredChecks(repo, pr, rollup, head)
	return checks, err
}

// Some gh failures share exit 1 with legitimate failing checks. Only a JSON
// observation or the CLI's explicit no-checks response verifies the read.
func (c *Client) fetchRequiredChecks(repo string, pr int, rollup any, head string) ([]RequiredCheck, bool, error) {
	args := []string{"gh", "pr", "checks", strconv.Itoa(pr), "--repo", repo}
	tail := []string{"--json", "name,state,link,bucket,workflow,description"}
	r, e := c.GitHub.Run(append(append(append([]string{}, args...), "--required"), tail...))
	if e != nil {
		return nil, false, e
	}
	items, _ := rollup.([]any)
	confirmedEmptyRollup := len(items) == 0
	fallback := strings.Contains(pytext.Lower(r.Err), "no required checks reported")
	var raw []any
	if !fallback {
		raw, e = parseChecks(r)
		if e != nil {
			return nil, false, e
		}
		fallback = len(raw) == 0
	}
	if fallback {
		r, e = c.GitHub.Run(append(args, tail...))
		if e != nil {
			return nil, false, e
		}
		if strings.HasPrefix(strings.TrimSpace(pytext.Lower(r.Err)), "no checks reported") {
			return []RequiredCheck{}, confirmedEmptyRollup, nil
		}
		raw, e = parseChecks(r)
		if e != nil {
			return nil, false, e
		}
	}
	verified := len(raw) > 0 || confirmedEmptyRollup && r.Code == 0 && strings.TrimSpace(r.Out) != ""
	pairs := map[[2]string]bool{}
	for _, v := range items {
		o, ok := v.(*pyjson.Object)
		if !ok {
			continue
		}
		name := o.Get("name")
		if !pyjson.Truthy(name) {
			name = o.Get("context")
		}
		url := o.Get("detailsUrl")
		if !pyjson.Truthy(url) {
			url = o.Get("targetUrl")
		}
		pairs[[2]string{text(name), redactText(url, 2000)}] = true
	}
	checks := []RequiredCheck{}
	for _, v := range raw {
		o, ok := v.(*pyjson.Object)
		if !ok {
			return nil, false, runtimeError("gh pr checks contained a non-object entry")
		}
		name := pytext.Strip(text(o.Get("name")))
		url := redactText(o.Get("link"), 2000)
		bucket := pytext.Lower(text(o.Get("bucket")))
		if name == "" || url == "" || !(bucket == "pass" || bucket == "fail" || bucket == "pending" || bucket == "skipping" || bucket == "cancel") {
			return nil, false, runtimeError("required check is missing name/link or has an unknown bucket")
		}
		if !pairs[[2]string{name, url}] {
			return nil, false, runtimeError("required check %s / %s does not match the head-bound status rollup", pyjson.Repr(name), pyjson.Repr(url))
		}
		var evidence []*pyjson.Object
		if bucket == "fail" || bucket == "cancel" {
			evidence, e = c.FetchCheckFailureEvidence(repo, o, head)
			if e != nil {
				return nil, false, e
			}
		}
		checks = append(checks, RequiredCheck{Name: name, URL: url, Bucket: bucket, State: text(o.Get("state")), Workflow: text(o.Get("workflow")), Description: RedactFailureText(o.Get("description")), Evidence: evidence})
	}
	return checks, verified, nil
}
func (c *Client) FetchPRHeadSHA(repo string, pr int) (string, error) {
	o, e := c.rereadPR(repo, pr, "headRefOid", "after required checks")
	if e != nil {
		return "", e
	}
	return text(o.Get("headRefOid")), nil
}

// FetchPRHeadBase re-reads the coordinates a PR commit list was computed for.
func (c *Client) FetchPRHeadBase(repo string, pr int) (string, string, error) {
	o, e := c.rereadPR(repo, pr, "headRefOid,baseRefName", "after its commits")
	if e != nil {
		return "", "", e
	}
	return text(o.Get("headRefOid")), text(o.Get("baseRefName")), nil
}

func (c *Client) rereadPR(repo string, pr int, fields, after string) (*pyjson.Object, error) {
	r, e := c.GitHub.Run([]string{"gh", "pr", "view", strconv.Itoa(pr), "--repo", repo, "--json", fields})
	if e != nil {
		return nil, e
	}
	if r.Code != 0 {
		return nil, runtimeError("could not re-read PR %s %s (exit %d): %s", fields, after, r.Code, RedactFailureText(r.Err))
	}
	v, e := decode(r.Out, "{}")
	if reviewprotocol.IsClass(e, reviewprotocol.ClassJSONDecodeError) {
		return nil, runtimeError("PR %s re-read returned malformed JSON: %s", fields, e)
	}
	if e != nil {
		return nil, e
	}
	o, ok := v.(*pyjson.Object)
	if !ok {
		return nil, runtimeError("PR %s re-read JSON was not an object", fields)
	}
	return o, nil
}
func (c *Client) LiveValidateCIRetry(repo string, pr int, head string, check RequiredCheck) (ActionsJobObservation, error) {
	o, e := c.FetchActionsJobObservation(repo, check.URL, head)
	if e != nil {
		return o, e
	}
	if o.State == Invalid {
		c.warn("WARN: cannot retry required check %s: %s (%s)", pyjson.Repr(check.Name), o.Reason, check.URL)
		return o, nil
	}
	if o.State == TransientUnavailable {
		c.warn("WARN: required-check retry validation is temporarily unavailable for %s: %s", pyjson.Repr(check.Name), o.Reason)
		return o, nil
	}
	if !o.Complete() {
		return o, nil
	}
	current, e := c.FetchPRHeadSHA(repo, pr)
	if reviewprotocol.IsClass(e, reviewprotocol.ClassRuntimeError) {
		c.warn("WARN: cannot retry required check %s: %s", pyjson.Repr(check.Name), e)
		o.State = TransientUnavailable
		o.Reason = e.Error()
		return o, nil
	}
	if e != nil {
		return o, e
	}
	if current != head {
		display := current
		if display == "" {
			display = "(missing)"
		}
		c.warn("WARN: cannot retry required check %s: PR head changed from %s to %s", pyjson.Repr(check.Name), head, display)
		o.State = HeadAdvanced
		o.Reason = "PR head changed after the Actions run observation"
	}
	return o, nil
}
func (c *Client) LiveRetryCI(repo string, check RequiredCheck, o ActionsJobObservation) (bool, error) {
	r, e := c.GitHub.Run([]string{"gh", "run", "rerun", o.Target.RunID, "--failed", "--repo", repo})
	if e != nil {
		return false, e
	}
	if r.Code != 0 {
		c.warn("WARN: gh run rerun failed for %s: %s", check.URL, RedactFailureText(r.Err))
		return false, nil
	}
	return true, nil
}
