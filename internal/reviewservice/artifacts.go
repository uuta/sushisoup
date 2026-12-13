// Package reviewservice implements the serve and status CLI operations. Python
// library entry points remain the owners of input preparation and consumers.
package reviewservice

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

// Assets are byte-exact json.dumps/schema and prompt literals from 4fa260e.
// Dynamic JSON always goes through pyjson, including the ASCII prompt mode.
//
//go:embed assets/*
var assets embed.FS

func asset(name string) string {
	raw, err := assets.ReadFile("assets/" + name)
	if err != nil {
		panic(err)
	}
	return string(raw)
}
func object(value any) *pyjson.Object {
	o, _ := value.(*pyjson.Object)
	if o == nil {
		return pyjson.O()
	}
	return o
}
func array(value any) []any { a, _ := value.([]any); return a }
func names(value any) []string {
	result := []string{}
	for _, v := range array(value) {
		result = append(result, v.(string))
	}
	return result
}
func text(o *pyjson.Object, key string) string { s, _ := o.Get(key).(string); return s }
func number(value any) float64 {
	switch n := value.(type) {
	case float64:
		return n
	default:
		var parsed float64
		fmt.Sscan(pyjson.Str(value), &parsed)
		return parsed
	}
}
func getDefault(o *pyjson.Object, key string, value any) any {
	if v, present := o.Lookup(key); present {
		return v
	}
	return value
}

func deref[T any](value *T) T {
	if value != nil {
		return *value
	}
	var zero T
	return zero
}
func executionError(code reviewprotocol.Code) error {
	return &reviewprotocol.Error{Class: string(reviewprotocol.ClassReviewExecutionError), Code: string(code), Uncertain: code == reviewprotocol.CodeExecutionOwnershipChanged || code == reviewprotocol.CodeProcessCleanupUncertain}
}
func errorCode(err error) string {
	var typed *reviewprotocol.Error
	if errors.As(err, &typed) {
		if typed.Code != "" {
			return typed.Code
		}
		return typed.Class
	}
	var path *os.PathError
	if errors.As(err, &path) {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return string(reviewprotocol.ClassFileNotFoundError)
		case errors.Is(err, os.ErrExist):
			return string(reviewprotocol.ClassFileExistsError)
		case errors.Is(err, os.ErrPermission):
			return string(reviewprotocol.ClassPermissionError)
		case errors.Is(err, syscall.EISDIR):
			return string(reviewprotocol.ClassIsADirectoryError)
		case errors.Is(err, syscall.ENOTDIR):
			return string(reviewprotocol.ClassNotADirectoryError)
		}
		return string(reviewprotocol.ClassOSError)
	}
	return fmt.Sprintf("%T", err)
}
func encoded(value any, mode pyjson.Mode) ([]byte, error) {
	raw, err := pyjson.Encode(value, mode)
	if err != nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassUnicodeEncodeError, err.Error())
	}
	return raw, nil
}
func ascii(value any) string {
	raw, err := encoded(value, pyjson.ASCII)
	if err != nil {
		panic(err)
	}
	return string(raw)
}
func render(template string, values map[string]string) string {
	// One pass: placeholders inside untrusted request text must remain data.
	var result strings.Builder
	for {
		start := strings.Index(template, "{{")
		if start < 0 {
			result.WriteString(template)
			break
		}
		end := strings.Index(template[start+2:], "}}")
		if end < 0 {
			panic("invalid prompt template")
		}
		end += start + 2
		result.WriteString(template[:start])
		key := template[start+2 : end]
		value, ok := values[key]
		if !ok {
			panic("missing prompt value: " + key)
		}
		result.WriteString(value)
		template = template[end+2:]
	}
	return result.String()
}

func (w *worker) checkedHead(worktree string) (string, error) {
	return gittext.CheckedHeadContext(w.d.cliContext(), w.d.Git, w.d.Environment, worktree)
}

func (e *execution) completedLenses(lenses []string) (*pyjson.Object, error) {
	results := pyjson.O()
	for _, name := range lenses {
		raw, value := e.completedArtifact(name)
		if raw == nil {
			continue
		}
		result, err := lensValidator(value)
		if err != nil {
			continue
		}
		if _, err = e.saveCallArtifact(name, raw, false); err != nil {
			return nil, err
		}
		results.Set(name, result)
	}
	return results, nil
}
func (e *execution) completedRouting(candidates []string) (any, *pyjson.Object) {
	_, value := e.completedArtifact("manager-routing")
	routing, err := reviewprotocol.ValidateOptionalRouting(value, candidates)
	if err != nil {
		return nil, nil
	}
	return value, routing
}

func (e *execution) completedArtifact(name string) ([]byte, any) {
	for attempt := e.attempt - 1; attempt >= 1; attempt-- {
		digest := e.job.Events.Calls[callCompletionKey(name, attempt)].SHA256
		if digest == "" {
			continue
		}
		raw, err := reviewprocess.ReadArtifact(e.callArtifactPath(name, attempt))
		if err != nil || reviewprocess.Digest(raw) != digest {
			continue
		}
		value, err := reviewprocess.DecodeJSON(raw)
		if err == nil {
			return raw, value
		}
	}
	return nil, nil
}
func (w *worker) selectedRequest(job *store.ReviewExecution) (*pyjson.Object, error) {
	selection, err := w.db.ReviewSelected(job.ExecutionID, job.CandidateSubmissionID)
	if err != nil {
		return nil, err
	}
	if selection == nil || selection.WorkflowIdentifier != "noninteractive" || selection.WorkflowVersion != "v1" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "missing or unsupported persisted review selection")
	}
	value, err := pyjson.Decode(selection.Input)
	if err != nil {
		return nil, err
	}
	input, err := encoded(value, pyjson.Canonical)
	if err != nil {
		return nil, err
	}
	if reviewprocess.Digest(input) != selection.InputSHA256 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "persisted candidate input changed")
	}
	request, err := reviewprotocol.ResolveRequest(object(value), selection.Configuration.ProtocolObject())
	if err != nil {
		return nil, err
	}
	raw, err := encoded(request, pyjson.Canonical)
	if err != nil {
		return nil, err
	}
	if request.Get("head_sha") != job.HeadSHA || reviewprocess.Digest(raw) != job.RequestSHA256 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "persisted review selection does not match execution")
	}
	return request, nil
}

func managerCandidates(worktree string, job *store.ReviewExecution, published *pyjson.Object) ([]any, error) {
	directory, err := reviewprocess.ExecutionArtifactDir(worktree, job.ExecutionID, job.ArtifactRelativePath)
	if err != nil {
		return nil, err
	}
	raw, err := reviewprocess.ReadArtifact(pathutil.Join(directory, "request.json"))
	if err != nil {
		return nil, err
	}
	if reviewprocess.Digest(raw) != job.RequestSHA256 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "completed execution request hash does not match")
	}
	value, err := reviewprocess.DecodeJSON(raw)
	if err != nil {
		return nil, err
	}
	request, ok := value.(*pyjson.Object)
	if !ok {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassAttributeError, "review request is not an object")
	}
	anchors := job.Events.Artifacts
	if anchors == nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "completed execution has no valid review artifact anchors")
	}
	managerRaw, err := reviewprocess.ReadArtifact(pathutil.Join(directory, "manager.json"))
	if err != nil {
		return nil, err
	}
	if reviewprocess.Digest(managerRaw) != anchors.Manager {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "manager artifact hash does not match completed execution")
	}
	results := pyjson.O()
	lensNames, isList := request.Get("lenses").([]any)
	if !isList || len(lensNames) == 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review request lens set is invalid")
	}
	seen := map[string]bool{}
	for _, value := range lensNames {
		name, isString := value.(string)
		if !isString {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassTypeError, "lens name is not a string")
		}
		if seen[name] {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review request lens set is invalid")
		}
		seen[name] = true
		path := pathutil.Join(directory, name+".json")
		raw, err := reviewprocess.ReadArtifact(path)
		if err != nil {
			return nil, err
		}
		if reviewprocess.Digest(raw) != anchors.Lenses[name] {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "lens artifact hash does not match completed execution")
		}
		value, err := reviewprocess.DecodeJSON(raw)
		if err != nil {
			return nil, err
		}
		result, err := reviewprotocol.ValidateReviewResult(value, path, false)
		if err != nil {
			return nil, err
		}
		results.Set(name, result)
	}
	if len(results.Fields) != len(anchors.Lenses) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "completed execution lens artifact anchors do not match request")
	}
	candidates, err := reviewprotocol.ManagerCandidates(results)
	if err != nil {
		return nil, err
	}
	value, err = reviewprocess.DecodeJSON(managerRaw)
	if err != nil {
		return nil, err
	}
	manager, err := reviewprotocol.ValidateManagerResult(value, candidates, true)
	if err != nil {
		return nil, err
	}
	manager, err = reviewprotocol.NormalizeReviewResult(results, manager)
	if err != nil {
		return nil, err
	}
	if published != nil {
		if _, err = reviewprotocol.ValidateManagerResult(published, candidates, true); err != nil {
			return nil, err
		}
		if !pyjson.Equal(published, manager) {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "published result does not match anchored manager artifact")
		}
	}
	return candidates, nil
}

// publicationInputError mirrors publish's Python try/except around the saved
// request and diff checks. ReviewExecutionError codes pass through unchanged.
func publicationInputError(err error) error {
	if errors.Is(err, reviewprocess.ErrNonRegularArtifact) || errors.Is(err, reviewprocess.ErrArtifactTooLarge) {
		return executionError(reviewprotocol.CodeSavedResultInvalid)
	}
	switch errorCode(err) {
	case string(reviewprotocol.ClassFileNotFoundError):
		return executionError(reviewprotocol.CodeSavedResultMissing)
	case string(reviewprotocol.ClassOSError), string(reviewprotocol.ClassPermissionError), string(reviewprotocol.ClassFileExistsError), string(reviewprotocol.ClassIsADirectoryError), string(reviewprotocol.ClassNotADirectoryError),
		string(reviewprotocol.ClassValueError), string(reviewprotocol.ClassJSONDecodeError), string(reviewprotocol.ClassUnicodeDecodeError):
		return executionError(reviewprotocol.CodeSavedResultInvalid)
	default:
		return err
	}
}

// finishPublication records known artifact failures using the publishing
// fence, whether the result was just produced or recovered on a later pass.
func (w *worker) finishPublication(repo string, issue int, worktree string, job *store.ReviewExecution) error {
	err := w.publish(repo, issue, worktree, job)
	if err == nil {
		return nil
	}
	code := errorCode(err)
	if !publicationArtifactFailure(code) {
		return errUnconfirmedReview
	}
	id := job.ExecutionID
	recorded, err := w.transition(id, deref(job.OwnerToken), "publishing", "failed", store.ReviewTransition{
		Code: pointer(code), Outcome: pointer("verification_required"), Next: pointer("verify"),
	})
	if err != nil || recorded == nil {
		return errUnconfirmedReview
	}
	fmt.Fprintf(w.errout, "review %s failed: %s; inspect execution status/logs\n", id, code)
	return nil
}

func publicationArtifactFailure(code string) bool {
	switch reviewprotocol.Code(code) {
	case reviewprotocol.CodeSavedResultMissing, reviewprotocol.CodeSavedResultInvalid, reviewprotocol.CodeDiffArtifactMissing,
		reviewprotocol.CodeDiffArtifactInvalid, reviewprotocol.CodeDiffArtifactValidationCancelled:
		return true
	default:
		return false
	}
}

const publicationDiffGrace = 2 * time.Second

// A publication already in progress can verify its diff during drain. Keep a
// single deadline across chunks after acquiring the publishing row lock.
func publicationDiffStop(stopping func() bool, now func() time.Time) func() bool {
	var deadline time.Time
	return func() bool {
		if deadline.IsZero() {
			if !stopping() {
				return false
			}
			deadline = now().Add(publicationDiffGrace)
			return false
		}
		return !now().Before(deadline)
	}
}

func (w *worker) publish(repo string, issue int, worktree string, job *store.ReviewExecution) error {
	directory, err := reviewprocess.ExecutionArtifactDir(worktree, job.ExecutionID, job.ArtifactRelativePath)
	if err != nil {
		return err
	}
	raw, err := reviewprocess.ReadArtifact(pathutil.Join(directory, "result.json"))
	if err != nil {
		return publicationInputError(err)
	}
	if reviewprocess.Digest(raw) != deref(job.ResultSHA256) {
		return executionError(reviewprotocol.CodeSavedResultInvalid)
	}
	value, err := reviewprocess.DecodeJSON(raw)
	if err != nil {
		return executionError(reviewprotocol.CodeSavedResultInvalid)
	}
	doc, err := reviewprotocol.ValidateReviewResult(value, "tmp/review-result.json", false)
	if err != nil {
		return executionError(reviewprotocol.CodeSavedResultInvalid)
	}
	candidates, err := managerCandidates(worktree, job, doc)
	if err != nil {
		return executionError(reviewprotocol.CodeSavedResultInvalid)
	}
	value, err = reviewprocess.ReadMetadata(pathutil.Join(directory, "optional-lens-decisions.json"))
	decisions, ok := value.(*pyjson.Object)
	switch {
	case errorCode(err) == string(reviewprotocol.ClassFileNotFoundError):
		decisions = pyjson.O()
	case err != nil:
		return publicationInputError(err)
	case !ok:
		return executionError(reviewprotocol.CodeSavedResultInvalid)
	}
	metrics := pyjson.O()
	if value, err := reviewprocess.ReadMetadata(pathutil.Join(directory, "metrics.json")); err == nil {
		metrics = object(value)
	}
	publish := func(tx PublishTx, run *store.ReviewRunSnapshot) error {
		current, err := tx.ExecutionForUpdate(job.ExecutionID)
		if err != nil {
			return err
		}
		if current == nil {
			return reviewprotocol.NewError(reviewprotocol.ClassTypeError, "execution disappeared")
		}
		if current.State != "publishing" {
			return nil
		}
		now := w.d.publicationNow
		if now == nil {
			now = time.Now
		}
		diffStop := publicationDiffStop(w.stopping, now)
		diffStop()
		requestRaw, err := reviewprocess.ReadArtifact(pathutil.Join(directory, "request.json"))
		if err != nil {
			return publicationInputError(err)
		}
		if reviewprocess.Digest(requestRaw) != current.RequestSHA256 {
			return executionError(reviewprotocol.CodeSavedResultInvalid)
		}
		value, err := reviewprocess.DecodeJSON(requestRaw)
		if err != nil {
			return publicationInputError(err)
		}
		request, err := reviewprotocol.ValidateRequest(value)
		if err != nil {
			return publicationInputError(err)
		}
		if _, err = reviewprocess.ValidateDiff(worktree, directory, request, diffStop); err != nil {
			return publicationInputError(err)
		}
		if err = tx.PersistReviewResult(store.NewReviewPublication(current, doc, request, decisions, metrics, candidates)); err != nil {
			return err
		}
		stale := run.Status != "reviewing" || run.PRNumber != nil || deref(run.Metadata.ExecutionID) != job.ExecutionID || run.Metadata.Generation != job.Generation
		if !stale {
			// A transaction retry can outlive the supervisor's CLI
			// context. Recheck HEAD within its own bounded drain budget.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(w.d.cliContext()), 10*time.Second)
			head, err := gittext.CheckedHeadContext(ctx, w.d.Git, w.d.Environment, worktree)
			cancel()
			if err != nil {
				return err
			}
			stale = head != job.HeadSHA
		}
		if stale {
			return tx.PublishObsolete(job.ExecutionID)
		}
		if err = reviewprocess.ExportReviewResult(worktree, raw); err != nil {
			return err
		}
		return tx.PublishComplete(job.ExecutionID)
	}
	err = w.db.ReviewLockedRun(repo, issue, publish)
	if w.d.cliContext().Done() == nil || err == nil {
		return err
	}
	if store.StatementTimedOut(err) {
		err = w.db.ReviewLockedRun(repo, issue, publish)
	}
	if err != nil && !publicationArtifactFailure(errorCode(err)) {
		return errUnconfirmedReview
	}
	return err
}
