package pmservice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

const (
	prBranchPublicationFailed      reviewprotocol.Code = "pr_branch_publication_failed"
	prCoordinatesMismatch          reviewprotocol.Code = "pr_coordinates_mismatch"
	prCreateDeadlineExceeded       reviewprotocol.Code = "pr_create_deadline_exceeded"
	prCreateFailed                 reviewprotocol.Code = "pr_create_failed"
	prCreatedIdentityUnverified    reviewprotocol.Code = "pr_created_identity_unverified"
	prDiscoveryFailed              reviewprotocol.Code = "pr_discovery_failed"
	prIdentityAmbiguous            reviewprotocol.Code = "pr_identity_ambiguous"
	prLocalHeadChanged             reviewprotocol.Code = "pr_local_head_changed"
	prLocalHeadVerificationFailed  reviewprotocol.Code = "pr_local_head_verification_failed"
	prRemoteHeadChanged            reviewprotocol.Code = "pr_remote_head_changed"
	prRemoteHeadUnavailable        reviewprotocol.Code = "pr_remote_head_unavailable"
	prRemoteHeadVerificationFailed reviewprotocol.Code = "pr_remote_head_verification_failed"
	prReviewedHeadMissing          reviewprotocol.Code = "pr_reviewed_head_missing"
	prWriterCompletionUnverified   reviewprotocol.Code = "pr_writer_completion_unverified"
	prWriterNotStarted             reviewprotocol.Code = "pr_writer_not_started"
)

type prNotAttempted struct{ Code, Reason string }

func (e *prNotAttempted) Error() string { return e.Reason }
func prePR(code reviewprotocol.Code, reason string) error {
	return &prNotAttempted{string(code), reason}
}
func uncertainPR(code reviewprotocol.Code) error {
	return &reviewprotocol.Error{Code: string(code), Uncertain: true}
}
func universal(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
func decodeGH(r gh.Result) (string, error) {
	if err := runnotify.DecodeGH(r); err != nil {
		return "", err
	}
	return universal(r.Out), nil
}
func strictObject(v any) (*pyjson.Object, error) {
	o, ok := v.(*pyjson.Object)
	if !ok || o == nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassAttributeError, "value has no attribute 'get'")
	}
	return o, nil
}
func falsyObject(v any) (*pyjson.Object, error) {
	if !pyjson.Truthy(v) {
		return pyjson.O(), nil
	}
	return strictObject(v)
}
func getDefault(o *pyjson.Object, key string) any {
	v, ok := o.Lookup(key)
	if !ok {
		return pyjson.O()
	}
	return v
}

type matchedPR struct {
	number      int
	title, body string
}

func (pr *matchedPR) validateText(run *store.PMRun, residualSection string) error {
	body := pr.body
	if !run.HasWritableIssue() && residualSection != "" {
		body = strings.TrimSuffix(body, "\n\n"+residualSection)
	}
	for _, value := range []string{pr.title, body} {
		if err := runPublication(run).ValidatePublication(value); err != nil {
			return prePR(prCoordinatesMismatch, err.Error())
		}
		if run.HasWritableIssue() && basesync.NonClosingIssueReferences(value, run.Repository, run.Issue) != value {
			return prePR(prCoordinatesMismatch, "the existing PR contains a closing reference to the shared issue; replace it with a non-closing reference before resuming")
		}
	}
	return nil
}

func (w *worker) matchingPR(run *store.PMRun, head string, hostArgs ...string) (*matchedPR, error) {
	repo, branch := run.Repository, run.Branch
	owner := strings.SplitN(repo, "/", 2)[0]
	r := w.d.GH.Run(append([]string{"api", "-X", "GET", "repos/" + repo + "/pulls", "-f", "state=open", "-f", "head=" + owner + ":" + branch, "-f", "per_page=100"}, hostArgs...))
	raw, err := decodeGH(r)
	if err != nil {
		return nil, err
	}
	if r.Code != 0 {
		return nil, prePR(prDiscoveryFailed, "could not verify whether the feature branch already has a PR")
	}
	if raw == "" {
		raw = "[]"
	}
	value, err := pyjson.DecodeWithOptions([]byte(raw), pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
	if err != nil {
		return nil, err
	}
	var rows []any
	switch v := value.(type) {
	case []any:
		rows = v
	case *pyjson.Object:
		for _, f := range v.Fields {
			rows = append(rows, f.Key)
		}
	case string:
		for _, r := range v {
			rows = append(rows, string(r))
		}
	default:
		return nil, reviewprotocol.NewError(reviewprotocol.ClassTypeError, "PR response is not iterable")
	}
	owned := []*pyjson.Object{}
	for _, v := range rows {
		row, e := strictObject(v)
		if e != nil {
			return nil, e
		}
		h, e := falsyObject(row.Get("head"))
		if e != nil {
			return nil, e
		}
		repository, e := strictObject(getDefault(h, "repo"))
		if e != nil {
			return nil, e
		}
		if !gh.SameRepository(repository.Get("full_name"), repo) {
			continue
		}
		user, e := strictObject(getDefault(h, "user"))
		if e != nil {
			return nil, e
		}
		if !gh.SameRepository(user.Get("login"), owner) || h.Get("ref") != branch {
			continue
		}
		owned = append(owned, row)
	}
	if len(owned) > 1 {
		return nil, prePR(prIdentityAmbiguous, "multiple repository-owned PRs exist for the feature branch")
	}
	if len(owned) == 0 {
		return nil, nil
	}
	row := owned[0]
	h, _ := falsyObject(row.Get("head"))
	// Match Python's or-chain: do not inspect base after a head mismatch.
	mismatch := h.Get("sha") != head
	var b *pyjson.Object
	if !mismatch {
		b, err = falsyObject(row.Get("base"))
		if err != nil {
			return nil, err
		}
		mismatch = b.Get("ref") != run.ParentBranch
	}
	if !mismatch {
		repository, e := strictObject(getDefault(b, "repo"))
		if e != nil {
			return nil, e
		}
		mismatch = !gh.SameRepository(repository.Get("full_name"), repo)
	}
	if mismatch {
		return nil, prePR(prCoordinatesMismatch, "existing PR does not match reviewed head/base/repository coordinates")
	}

	value, exists := row.Lookup("number")
	if !exists {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassKeyError, "'number'")
	}
	var number int
	switch v := value.(type) {
	case bool:
		if v {
			number = 1
		}
	case string:
		number, err = strconv.Atoi(pytext.Strip(v))
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "cannot convert non-finite float to integer")
		}
		number = int(v)
	default:
		number, err = strconv.Atoi(pyjson.Str(value))
	}
	if err != nil {
		return nil, err
	}
	return &matchedPR{number: number, title: text(row, "title"), body: text(row, "body")}, nil
}

var reviewedSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func quoteBranch(s string) string {
	var out strings.Builder
	for _, b := range []byte(s) {
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.ContainsRune("_.-~", rune(b)) {
			out.WriteByte(b)
		} else {
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}
func (w *worker) verifyPRRemoteHead(run *store.PMRun, head string, hostArgs ...string) error {
	r := w.d.GH.Run(append([]string{"api", "repos/" + run.Repository + "/commits/" + quoteBranch(run.Branch), "--jq", ".sha"}, hostArgs...))
	raw, e := decodeGH(r)
	if e != nil {
		return e
	}
	if r.Code != 0 {
		return prePR(prRemoteHeadUnavailable, "could not verify the published feature branch on GitHub")
	}
	if pytext.Strip(raw) != head {
		return prePR(prRemoteHeadChanged, "remote feature branch does not equal the reviewed HEAD")
	}
	return nil
}

func (w *worker) preparePR(cfg config.Repository, run *store.PMRun, job *store.PMStep) (number int, err error) {
	input := protocolDocument(job.Input)
	head := text(input, "head_sha")
	if !reviewedSHA.MatchString(head) {
		return 0, prePR(prReviewedHeadMissing, "PR preparation is missing its reviewed HEAD")
	}
	repo, writerRepo := run.Repository, run.Repository
	var hostArgs []string
	if !run.HasWritableIssue() || text(input, "review_status") == "residual" {
		hostArgs = []string{"--hostname", gh.ResidualHost}
		writerRepo = gh.ResidualHost + "/" + repo
	}
	result := protocolDocument(job.Result)
	body, title := text(result, "body"), text(result, "title")
	if run.HasWritableIssue() {
		body = basesync.NonClosingIssueReferences(body, repo, run.Issue)
		title = basesync.NonClosingIssueReferences(title, repo, run.Issue)
	} else {
		body += "\n\nTask run: " + run.RunID
		for _, value := range []string{title, body} {
			if err := runPublication(run).ValidatePublication(value); err != nil {
				return 0, prePR("external_task_publication_rejected", err.Error())
			}
		}
	}
	wt := worktree(cfg, run)
	stage := prLocalHeadVerificationFailed
	var existing *matchedPR
	externalResidual := !run.HasWritableIssue() && text(input, "review_status") == "residual"
	err = guarded(func() error {
		actual, e := gittext.CheckedHeadContext(w.d.cliContext(), w.d.Git, w.d.Environment, wt)
		if e != nil {
			return e
		}
		if actual != head {
			return prePR(prLocalHeadChanged, "local branch HEAD changed after the authorized review")
		}
		stage = prDiscoveryFailed
		existing, e = w.matchingPR(run, head, hostArgs...)
		if e != nil {
			return e
		}
		if existing != nil && !externalResidual {
			if e := existing.validateText(run, ""); e != nil {
				return e
			}
		}
		stage = prBranchPublicationFailed
		if existing == nil {
			e = w.push(wt, cfg.DefaultBranch, run, head)
		} else {
			e = w.checkIssueCommits(wt, run, head)
		}
		if e != nil {
			return e
		}
		stage = prRemoteHeadVerificationFailed
		if e = w.verifyPRRemoteHead(run, head, hostArgs...); e != nil {
			return e
		}
		actual, e = gittext.CheckedHeadContext(w.d.cliContext(), w.d.Git, w.d.Environment, wt)
		if e != nil {
			return e
		}
		if actual != head {
			return prePR(prLocalHeadChanged, "local branch HEAD changed after the authorized review")
		}
		return nil
	})
	if err != nil {
		var p *prNotAttempted
		if errors.As(err, &p) {
			return 0, err
		}
		reason := map[reviewprotocol.Code]string{
			prLocalHeadVerificationFailed:  "could not read the reviewed local commit; check the assigned worktree",
			prDiscoveryFailed:              "could not verify existing PR identity; check GitHub access and retry the observation",
			prBranchPublicationFailed:      "could not publish the reviewed feature branch with a guarded non-force push; check the assigned branch, push destination/access, and remote history before retrying",
			prRemoteHeadVerificationFailed: "could not verify published/local HEAD after branch publication",
		}[stage]
		return 0, prePR(stage, reason)
	}
	links, err := w.fileResidualIssues(run, job, head)
	if err != nil {
		return 0, err
	}
	// The numeric links come from verified filings. The finding titles are still task text.
	for _, link := range links {
		if err := runPublication(run).ValidatePublication(strings.Join(strings.Fields(link.Title), " ")); err != nil {
			return 0, prePR("external_task_publication_rejected", err.Error())
		}
	}
	section := pmprotocol.ResidualIssueSection(links)
	proof := gh.ResidualPR{Repository: repo, HeadSHA: head,
		HeadBranch: run.Branch, BaseBranch: run.ParentBranch, Section: section}
	if section != "" {
		if existing == nil {
			body += "\n\n" + section
			if err := proof.VerifyMarkdown(w.d.GH.Run, body); err != nil {
				return 0, prePR(store.ResidualPreviewUnverified, err.Error())
			}
		}
		actual, err := gittext.CheckedHeadContext(w.d.cliContext(), w.d.Git, w.d.Environment, wt)
		if err != nil {
			return 0, prePR(prLocalHeadVerificationFailed, "could not verify HEAD after filing residual review issues")
		}
		if actual != head {
			return 0, prePR(prLocalHeadChanged, "local branch HEAD changed while filing residual review issues")
		}
		if err := w.verifyPRRemoteHead(run, head, hostArgs...); err != nil {
			var typed *prNotAttempted
			if errors.As(err, &typed) {
				return 0, err
			}
			return 0, prePR(prRemoteHeadVerificationFailed, "could not verify remote HEAD after filing residual review issues")
		}
	}
	recordResidualPR := func(number int) error {
		if section == "" {
			return nil
		}
		proof.Number = number
		if err := w.verifyResidualPR(wt, proof); err != nil {
			return prePR("residual_pr_revalidation_failed", err.Error())
		}
		return w.db.PMRecordResidualPR(run, job, number, section)
	}
	if existing != nil {
		if externalResidual {
			if err := existing.validateText(run, section); err != nil {
				return 0, err
			}
		}
		return existing.number, recordResidualPR(existing.number)
	}
	if section != "" {
		if err := w.db.PMRecordResidualPR(run, job, 0, ""); err != nil {
			return 0, err
		}
	}
	writerHead := run.Branch
	if run.HasWritableIssue() {
		writerHead = strings.SplitN(repo, "/", 2)[0] + ":" + writerHead
	}
	command := runtimeenv.Command(context.Background(), w.d.Environment, "gh", "pr", "create", "--repo", writerRepo, "--base", run.ParentBranch, "--head", writerHead, "--title", title, "--body", body)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	deadline := w.d.Now().Add(duration(w.d.PRWriterTimeout, 60*time.Second))
	if err = command.Start(); err != nil {
		return 0, prePR(prWriterNotStarted, "could not start gh pr create; check the GitHub CLI installation")
	}
	// This group is always the session created by this invocation, never a stored PID.
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	waited := false
	defer func() {
		if err == nil {
			return
		}
		if !waited {
			select {
			case <-done:
				waited = true
			default:
				if cleanup := w.stopWriter(command.Process.Pid); cleanup != nil {
					err = cleanup
				}
			}
		}
		var typed *reviewprotocol.Error
		if errors.As(err, &typed) && typed.Code != "" {
			return
		}
		var p *prNotAttempted
		if errors.As(err, &p) {
			err = uncertainPR(reviewprotocol.Code(p.Code))
		} else {
			err = uncertainPR(prWriterCompletionUnverified)
		}
	}()
	err = guarded(func() error {
		if e := w.db.PMRecordEffectProcess(job.ID, command.Process.Pid, command.Process.Pid, deadline); e != nil {
			return e
		}
		ctx, cancel := context.WithTimeout(w.d.cliContext(), duration(w.d.PRWriterTimeout, 60*time.Second))
		defer cancel()
		var processErr error
		select {
		case processErr = <-done:
			waited = true
		case <-ctx.Done():
			if e := w.stopWriter(command.Process.Pid); e != nil {
				return e
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return uncertainPR(prCreateDeadlineExceeded)
			}
			return uncertainPR(prWriterCompletionUnverified)
		}
		if !utf8.Valid(stdout.Bytes()) || !utf8.Valid(stderr.Bytes()) {
			return reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "gh pr create output is not UTF-8")
		}
		if e := w.db.PMCompleteEffectProcess(job.ID); e != nil {
			return e
		}
		if processErr != nil {
			return uncertainPR(prCreateFailed)
		}
		verified, e := w.matchingPR(run, head, hostArgs...)
		if e != nil {
			return e
		}
		if verified == nil {
			return uncertainPR(prCreatedIdentityUnverified)
		}
		if err := verified.validateText(run, section); err != nil {
			return err
		}
		if err := recordResidualPR(verified.number); err != nil {
			return err
		}
		number = verified.number
		return nil
	})
	return
}
func (w *worker) verifyResidualPR(wt string, proof gh.ResidualPR) error {
	return proof.Verify(w.d.GH.Run, func() (string, error) {
		return gittext.CheckedHeadContext(w.d.cliContext(), w.d.Git, w.d.Environment, wt)
	})
}

func (w *worker) stopWriter(pid int) error {
	for _, phase := range []struct {
		signal syscall.Signal
		wait   time.Duration
	}{{syscall.SIGTERM, duration(w.d.TermGrace, 10*time.Second)}, {syscall.SIGKILL, duration(w.d.KillGrace, time.Second)}} {
		e := syscall.Kill(-pid, phase.signal)
		if e != nil && !errors.Is(e, syscall.ESRCH) && !errors.Is(e, syscall.EPERM) {
			return uncertainPR(reviewprotocol.CodeProcessCleanupUncertain)
		}
		deadline := time.Now().Add(phase.wait)
		for time.Now().Before(deadline) {
			e = syscall.Kill(-pid, 0)
			if errors.Is(e, syscall.ESRCH) {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return uncertainPR(reviewprotocol.CodeProcessCleanupUncertain)
}
