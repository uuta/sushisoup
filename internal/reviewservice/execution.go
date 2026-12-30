package reviewservice

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

type callFailure struct {
	err      error
	identity store.ReviewCall
}

func (e *callFailure) Error() string { return e.err.Error() }
func (e *callFailure) Unwrap() error { return e.err }
func pointer(value string) *string   { return &value }
func outcome(code string) (string, string) {
	switch reviewprotocol.Code(code) {
	case reviewprotocol.CodeRequestOrHeadChanged:
		return "stale", "obsolete"
	case reviewprotocol.CodePermissionRequired, reviewprotocol.CodeProductDecisionRequired, reviewprotocol.CodeBudgetExhausted, reviewprotocol.CodeQueueDeadlineExceeded:
		return "human_attention", "human"
	default:
		return "verification_required", "verify"
	}
}
func completedOutcome(result *pyjson.Object) (string, string) {
	if result.Get("status") != "blocked" {
		return "completed", "consume"
	}
	if member(result.Get("blocker_kind"), "product", "permission", "budget") {
		return "human_attention", "human"
	}
	return "verification_required", "verify"
}
func member(value any, choices ...string) bool {
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}

type execution struct {
	w                                    *worker
	repo, worktree, directory, id, owner string
	issue, attempt                       int
	job                                  *store.ReviewExecution
	request, profile, metrics            *pyjson.Object
	artifactHashes                       map[string]string
	deadline, started                    time.Time
	mu                                   sync.Mutex
	cancel                               atomic.Bool
}

func (w *worker) execute(repo string, issue int, worktree string, job *store.ReviewExecution) error {
	directory, err := reviewprocess.ExecutionArtifactDir(worktree, job.ExecutionID, job.ArtifactRelativePath)
	if err != nil {
		return err
	} // Deliberately before failure classification.
	deadline, err := job.DeadlineAt.Time()
	if err != nil {
		return err
	}
	e := &execution{w: w, repo: repo, issue: issue, worktree: worktree, directory: directory, id: job.ExecutionID, owner: deref(job.OwnerToken), attempt: job.AttemptCount, job: job, deadline: time.Now().Add(time.Until(deadline)), started: time.Now()}
	if e.attempt == 0 {
		e.attempt = 1
	}
	e.metrics = pyjson.O("execution_id", e.id, "generation", job.Generation, "model_call_count", 0, "model_calls_by_stage", pyjson.O("floor", 0, "optional", 0, "manager", 0), "input_bytes_by_lens", pyjson.O(), "reviewed_diff_bytes", 0, "diff_prompt_bytes", 0, "diff_transport", nil, "queue_wait_seconds", 0.0, "floor_runtime_seconds", 0.0, "optional_runtime_seconds", 0.0, "manager_runtime_seconds", 0.0, "total_runtime_seconds", 0.0)
	if enqueued, err := job.EnqueuedAt.Time(); err == nil && job.StartedAt != nil {
		if started, err := job.StartedAt.Time(); err == nil {
			e.metrics.Set("queue_wait_seconds", max(0.0, started.Sub(enqueued).Seconds()))
		}
	}
	err = e.runSafely()
	if err == nil || errors.Is(err, errUnconfirmedReview) {
		return err
	}
	var typed *reviewprotocol.Error
	uncertain := errors.As(err, &typed) && typed.Uncertain
	var failed *callFailure
	if errors.As(err, &failed) {
		eventErr := w.db.ReviewCallEvent(e.id, e.owner, "failed_call", failed.identity)
		switch {
		case eventErr == nil:
		case uncertain:
			fmt.Fprintf(w.errout, "review-service: failed-call event could not be saved (%T)\n", eventErr)
		case w.d.cliContext().Done() == nil:
			return eventErr
		case store.StatementTimedOut(eventErr):
			fmt.Fprintln(w.errout, "review-service: failed-call event timed out")
		default:
			return errUnconfirmedReview
		}
	}
	code := errorCode(err)
	e.metrics.Set("total_runtime_seconds", time.Since(e.started).Seconds())
	e.metrics.Set("error_code", code)
	transition := func(state, outcome, next string, details *string) error {
		_, err := w.transition(e.id, e.owner, "running", state, store.ReviewTransition{Code: pointer(code), Outcome: pointer(outcome), Next: pointer(next), Details: details})
		return err
	}
	var transitionErr error
	if uncertain {
		transitionErr = transition("uncertain", "uncertain_writer", "inspect_writer", nil)
	} else if member(code, string(reviewprotocol.CodeMalformedStream), string(reviewprotocol.CodeNonzeroExit),
		string(reviewprotocol.CodeProviderFailure), string(reviewprotocol.CodeMissingOrDuplicateTerminal), string(reviewprotocol.CodeTruncatedStream)) {
		head, headErr := w.checkedHead(worktree)
		if headErr != nil {
			transitionErr = transition("failed", "verification_required", "verify", nil)
		} else if head != job.HeadSHA {
			transitionErr = transition("obsolete", "stale", "obsolete", nil)
		} else {
			retry, reason, retryErr := w.db.ReviewRetry(repo, issue, e.id, e.owner, code, job.HeadSHA, job.RequestSHA256)
			transitionErr = retryErr
			if retryErr != nil && w.d.cliContext().Done() != nil {
				if !store.StatementTimedOut(retryErr) {
					return errUnconfirmedReview
				}
				transitionErr = transition("failed", "verification_required", "verify", nil)
			}
			if retryErr == nil && retry == nil {
				state, outcome, next := "failed", "verification_required", "verify"
				switch reason {
				case store.ReviewRetryAttemptExhausted:
					outcome, next = "human_attention", "human"
				case store.ReviewRetryAssignmentChanged, store.ReviewRetryInputChanged:
					state, outcome, next = "obsolete", "stale", "obsolete"
				}
				transitionErr = transition(state, outcome, next, nil)
			}
		}
	} else {
		outcome, next := outcome(code)
		state := "failed"
		if outcome == "stale" {
			state = "obsolete"
		}
		var details *string
		if typed != nil && typed.MustFixDetails != "" {
			details = pointer(typed.MustFixDetails)
		}
		transitionErr = transition(state, outcome, next, details)
	}
	if transitionErr != nil {
		return transitionErr
	}
	_ = reviewprocess.PersistMetrics(directory, e.metrics, e.attempt)
	return err
}
func (e *execution) runSafely() (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprint(recovered))
		}
	}()
	return e.run()
}
func (e *execution) addMetric(key string, amount float64) {
	e.metrics.Set(key, number(e.metrics.Get(key))+amount)
}
func (e *execution) locked(fn func() error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return fn()
}

func (e *execution) call(name string, policy []any, prompt, stage, schema string, validate func(any) (any, error)) (any, error) {
	prompt, err := reviewprocess.ProviderPrompt(e.w.tipsCheckout, prompt, policy[0].(string), schema)
	if err != nil {
		return nil, err
	}
	if name != "manager" {
		return e.callPrepared(name, policy, prompt, stage, schema, validate)
	}
	var validationErr error
	result, err := e.callPrepared(name, policy, prompt, stage, schema, func(value any) (any, error) {
		result, err := validate(value)
		if err != nil && validationErr == nil {
			validationErr = err
		}
		return result, err
	})
	if errorCode(err) != string(reviewprotocol.CodeInvalidFinalResult) {
		return result, err
	}
	if e.job.Events.ManagerFormatRetried || e.w.stopping() || e.cancel.Load() {
		return result, err
	}
	run, checkErr := e.w.db.ReviewRunSnapshot(e.repo, e.issue)
	if checkErr != nil {
		return nil, checkErr
	}
	if run == nil || run.Status != "reviewing" || deref(run.Metadata.ExecutionID) != e.id || run.Metadata.Generation != e.job.Generation {
		return nil, executionError(reviewprotocol.CodeRequestOrHeadChanged)
	}
	head, checkErr := e.w.checkedHead(e.worktree)
	if checkErr != nil {
		return nil, checkErr
	}
	raw, checkErr := reviewprocess.ReadArtifact(pathutil.Join(e.directory, "request.json"))
	if checkErr != nil {
		return nil, checkErr
	}
	if head != e.job.HeadSHA || reviewprocess.Digest(raw) != e.job.RequestSHA256 {
		return nil, executionError(reviewprotocol.CodeRequestOrHeadChanged)
	}
	if _, checkErr = reviewprocess.ValidateDiff(e.worktree, e.directory, e.request, e.w.stopping); checkErr != nil {
		return nil, checkErr
	}
	if !e.deadline.After(time.Now().Add(2 * time.Second)) {
		return result, err
	}
	if checkErr = e.w.db.ReviewCallEvent(e.id, e.owner, "manager_format_retry", store.ReviewCall{ErrorCode: string(reviewprotocol.CodeInvalidFinalResult), Attempt: e.attempt}); checkErr != nil {
		return nil, checkErr
	}
	diagnostic := string(reviewprotocol.CodeInvalidFinalResult)
	if validationErr != nil {
		diagnostic = validationErr.Error()
	}
	prompt += fmt.Sprintf("\nPrevious manager response failed validation: %q", diagnostic)
	return e.callPrepared("manager-format-retry", policy, prompt, "manager", schema, validate)
}

func (e *execution) callPrepared(name string, policy []any, prompt, stage, schema string, validate func(any) (any, error)) (result any, err error) {
	artifactName := name
	if name == "manager-format-retry" {
		artifactName = "manager"
	}
	roleName := artifactName
	if artifactName == "manager" || name == "manager-routing" {
		roleName = "manager"
	}
	role := "review." + strings.Split(text(e.profile, "profile"), "/")[0] + "." + roleName
	identity := store.ReviewCall{Role: role, Engine: policy[0].(string), Model: policy[1].(string), Effort: policy[2].(string), Call: name, Attempt: e.attempt}
	var usage *reviewprocess.Usage
	observed := time.Time{}
	defer func() {
		if usage == nil {
			return
		}
		outcome := "completed"
		if err != nil {
			outcome = "failed"
		}
		_ = e.locked(func() error {
			if saveErr := e.w.db.RecordModelCallUsage(store.ModelCallUsage{Source: "review", ExecutionID: e.id, CallName: name, Attempt: e.attempt, Engine: policy[0].(string), Model: policy[1].(string), Effort: policy[2].(string), Outcome: outcome, ObservedAt: observed, Usage: *usage}); saveErr != nil {
				fmt.Fprintf(e.w.errout, "WARN: model usage save: %T\n", saveErr)
			}
			return nil
		})
	}()
	insideCall := false
	defer func() {
		if recovered := recover(); recovered != nil {
			err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprint(recovered))
		}
		if err != nil && insideCall {
			identity.ErrorCode = errorCode(err)
			err = &callFailure{err, identity}
			eventErr := e.locked(func() error {
				return e.w.db.ReviewCallEvent(e.id, e.owner, fmt.Sprintf("%s_failure_attempt_%d", name, e.attempt), identity)
			})
			switch {
			case eventErr == nil:
			case reviewprotocol.IsUncertain(err):
				fmt.Fprintf(e.w.errout, "review-service: attempt failure event could not be saved (%T)\n", eventErr)
			default:
				err = eventErr
			}
		}
	}()
	err = e.locked(func() error {
		e.metrics.Set("model_call_count", int(number(e.metrics.Get("model_call_count")))+1)
		stages := object(e.metrics.Get("model_calls_by_stage"))
		stages.Set(stage, int(number(stages.Get(stage)))+1)
		object(e.metrics.Get("input_bytes_by_lens")).Set(name, len(prompt))
		if err := e.w.db.ReviewCallEvent(e.id, e.owner, fmt.Sprintf("%s_policy_attempt_%d", name, e.attempt), identity); err != nil {
			return err
		}
		return e.w.db.ReviewEvent(e.id, e.owner, name+"_started")
	})
	if err != nil {
		return nil, err
	}
	first := true
	event := func(value *pyjson.Object) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		if first {
			if err := e.w.db.ReviewEvent(e.id, e.owner, name+"_first_event"); err != nil {
				return err
			}
			first = false
		}
		tool := ""
		if object(value.Get("item")).Get("type") == "command_execution" {
			tool = "tool_finished"
			if value.Get("type") == "item.started" {
				tool = "tool_started"
			}
		}
		for _, part := range array(object(value.Get("message")).Get("content")) {
			kind := object(part).Get("type")
			if kind == "tool_use" {
				tool = "tool_started"
			} else if kind == "tool_result" {
				tool = "tool_finished"
			}
		}
		if tool != "" {
			return e.w.db.ReviewEvent(e.id, e.owner, name+"_"+tool)
		}
		return nil
	}
	logName := name
	if e.attempt > 1 {
		logName = fmt.Sprintf("%s-attempt-%d", name, e.attempt)
	}
	insideCall = true
	argv, err := reviewprocess.CLIArgv(policy[0].(string), policy[1].(string), policy[2].(string), schema)
	if err != nil {
		return nil, err
	}
	if policy[0] == "codex" && e.w.d.Codex != "" {
		argv[0] = e.w.d.Codex
	}
	if policy[0] == "claude" && e.w.d.Claude != "" {
		argv[0] = e.w.d.Claude
	}
	result, err = e.w.d.Model.Run(reviewprocess.Options{Argv: argv, Prompt: prompt, Engine: policy[0].(string), Worktree: e.worktree, ServiceDir: e.w.serviceCwd, LogDir: pathutil.Join(e.directory, logName), Deadline: e.deadline, LookupEnv: e.w.d.LookupEnv, SakanaHome: e.w.d.sakanaHome, RuntimeEnvFile: e.w.d.runtimeEnvFile, Cancelled: func() bool { return e.w.stopping() || e.cancel.Load() }, OnEvent: event, OnUsage: func(u reviewprocess.Usage) { usage = &u; observed = time.Now() }, Validate: func(value any) error { _, err := validate(value); return err }})
	if err != nil {
		return nil, err
	}
	if artifactName == "manager" {
		result, err = validate(result)
		if err != nil {
			return nil, err
		}
	}
	insideCall = false
	raw, err := encoded(result, pyjson.Unicode)
	if err != nil {
		return nil, err
	}
	digest, err := e.saveCallArtifact(artifactName, raw, e.attempt > 1)
	if err != nil {
		return nil, err
	}
	err = e.locked(func() error {
		return e.w.db.ReviewCallEvent(e.id, e.owner, callCompletionKey(name, e.attempt), store.ReviewCall{SHA256: digest, CompletedAt: time.Now().UTC().Format(time.RFC3339Nano)})
	})
	return result, err
}

func callCompletionKey(name string, attempt int) string {
	return fmt.Sprintf("%s_completed_attempt_%d", name, attempt)
}

func (e *execution) callArtifactPath(name string, attempt int) string {
	if attempt > 1 {
		return pathutil.Join(e.directory, fmt.Sprintf("%s.attempt-%d.json", name, attempt))
	}
	return pathutil.Join(e.directory, name+".json")
}

func (e *execution) saveCallArtifact(name string, raw []byte, saveAttempt bool) (string, error) {
	if saveAttempt {
		if err := reviewprocess.AtomicWrite(e.callArtifactPath(name, e.attempt), raw); err != nil {
			return "", err
		}
	}
	if err := reviewprocess.AtomicWrite(e.callArtifactPath(name, 1), raw); err != nil {
		return "", err
	}
	digest := reviewprocess.Digest(raw)
	e.mu.Lock()
	if e.artifactHashes == nil {
		e.artifactHashes = make(map[string]string)
	}
	e.artifactHashes[name] = digest
	e.mu.Unlock()
	return digest, nil
}

func lensValidator(value any) (any, error) {
	return reviewprotocol.ValidateReviewResult(value, "tmp/review-result.json", true)
}

func managerValidator(lenses *pyjson.Object, candidates []any, canonicalIDs map[string]string) func(any) (any, error) {
	return func(value any) (any, error) {
		manager, ok := value.(*pyjson.Object)
		if !ok || manager == nil {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassTypeError, "manager result is not an object")
		}
		// The provider and artifact validators can receive the same raw object.
		manager = manager.Copy()
		if dispositions, ok := manager.Get("dispositions").([]any); ok {
			translated := make([]any, len(dispositions))
			for i, value := range dispositions {
				translated[i] = value
				disposition, _ := value.(*pyjson.Object)
				rawID, present := disposition.Lookup("candidate_id")
				if !present {
					continue
				}
				alias, ok := rawID.(string)
				if !ok {
					return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "manager disposition candidate_id must be a short ID such as C1")
				}
				id, ok := canonicalIDs[alias]
				if !ok {
					return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "manager dispositions contain an unknown candidate")
				}
				translatedDisposition := disposition.Copy()
				translatedDisposition.Set("candidate_id", id)
				translated[i] = translatedDisposition
			}
			manager.Set("dispositions", translated)
		}
		normalized, err := reviewprotocol.NormalizeReviewResult(lenses, manager)
		if err != nil {
			return nil, err
		}
		return reviewprotocol.ValidateManagerResult(normalized, candidates, false)
	}
}

func (e *execution) parallel(lenses []string, results *pyjson.Object, common, stage, schema string) error {
	started := time.Now()
	type completion struct {
		name   string
		result any
		err    error
	}
	completed := make(chan completion, len(lenses))
	count := 0
	focusValue, _ := reviewprocess.DecodeJSON([]byte(asset("lens_focus.json")))
	focus := object(focusValue)
	for _, name := range lenses {
		if _, present := results.Lookup(name); present {
			continue
		}
		count++
		go func(name string) {
			var result any
			var err error
			defer func() {
				if recovered := recover(); recovered != nil {
					err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprint(recovered))
				}
				completed <- completion{name, result, err}
			}()
			policy, policyErr := reviewprotocol.PolicyForLens(e.request, name)
			if policyErr != nil {
				err = policyErr
				return
			}
			result, err = e.call(name, policy, "Review ONLY the "+name+" perspective. "+text(focus, name)+" Do not decide overall success.\n"+common, stage, schema, lensValidator)
		}(name)
	}
	failures := []error{}
	for n := 0; n < count; n++ {
		c := <-completed
		if c.err != nil {
			failures = append(failures, c.err)
			e.cancel.Store(true)
		} else {
			results.Set(c.name, c.result)
		}
	}
	if len(failures) > 0 {
		for _, err := range failures {
			if reviewprotocol.IsUncertain(err) {
				return err
			}
		}
		return failures[0]
	}
	e.metrics.Set(stage+"_runtime_seconds", time.Since(started).Seconds())
	return nil
}

func (e *execution) run() error {
	if e.job.CandidateSubmissionID != nil {
		selected, err := e.w.selectedRequest(e.job)
		if err != nil {
			return err
		}
		raw, err := encoded(selected, pyjson.Canonical)
		if err != nil {
			return err
		}
		if reviewprocess.Digest(raw) != e.job.RequestSHA256 {
			return executionError(reviewprotocol.CodeRequestOrHeadChanged)
		}
		if err = reviewprocess.WriteImmutable(pathutil.Join(e.directory, "request.json"), raw, "selected review request"); err != nil {
			return err
		}
	}
	raw, err := reviewprocess.ReadArtifact(pathutil.Join(e.directory, "request.json"))
	if err != nil {
		return err
	}
	if reviewprocess.Digest(raw) != e.job.RequestSHA256 {
		return executionError(reviewprotocol.CodeRequestOrHeadChanged)
	}
	head, err := e.w.checkedHead(e.worktree)
	if err != nil {
		return err
	}
	if head != e.job.HeadSHA {
		return executionError(reviewprotocol.CodeRequestOrHeadChanged)
	}
	value, err := reviewprocess.DecodeJSON(raw)
	if err != nil {
		return err
	}
	e.request, err = reviewprotocol.ValidateRequest(value)
	if err != nil {
		return err
	}
	e.profile, err = reviewprotocol.RequestSpecification(e.request)
	if err != nil {
		return err
	}
	floor := names(e.profile.Get("floor"))
	policy := array(e.profile.Get("manager"))
	exactDiffBytes, err := reviewprocess.ValidateDiff(e.worktree, e.directory, e.request, e.w.stopping)
	if err != nil {
		return err
	}
	schema := pathutil.Join(e.directory, "schema.json")
	if err = reviewprocess.AtomicWrite(schema, []byte(asset("review_schema.json"))); err != nil {
		return err
	}
	e.metrics.Set("review_mode", getDefault(e.request, "review_mode", "initial"))
	e.metrics.Set("review_profile", e.profile.Get("profile"))
	e.metrics.Set("reviewed_diff_bytes", exactDiffBytes)
	diffRaw, err := encoded(e.request.Get("diff"), pyjson.Unicode)
	if err != nil {
		return err
	}
	e.metrics.Set("diff_prompt_bytes", len(diffRaw))
	transport := "inline"
	instruction := asset("inline.txt") + " "
	if manifest, ok := e.request.Get("diff").(*pyjson.Object); ok {
		transport = "artifact"
		e.metrics.Set("diff_artifact_relative_path", manifest.Get("artifact_relative_path"))
		e.metrics.Set("diff_artifact_sha256", manifest.Get("sha256"))
		instruction = render(asset("artifact.txt"), map[string]string{"artifact_path_repr": pytext.Repr(text(manifest, "artifact_relative_path"))}) + " "
	}
	e.metrics.Set("diff_transport", transport)
	inputs := pyjson.O()
	inputs.Set("contract", e.request.Get("contract"))
	inputs.Set("default_contract", pmprotocol.DefaultContract())
	for _, key := range []string{"diff", "verification", "dropped_lenses"} {
		inputs.Set(key, e.request.Get(key))
	}
	for _, key := range []string{"base_sha", "target_base_sha", "parent_branch", "branch_changed_paths"} {
		inputs.Set(key, e.request.Get(key))
	}
	inputs.Set("review_mode", getDefault(e.request, "review_mode", "initial"))
	inputs.Set("reviewed_from_sha", getDefault(e.request, "reviewed_from_sha", e.request.Get("base_sha")))
	inputs.Set("head_sha", e.request.Get("head_sha"))
	for _, key := range []string{"directly_affected_paths", "prior_accepted_findings", "prior_verification_evidence", "prior_review_dispositions"} {
		inputs.Set(key, getDefault(e.request, key, []any{}))
	}
	common := render(asset("common.txt"), map[string]string{"diff_instruction": instruction, "review_inputs": ascii(inputs)})
	results, err := e.completedLenses(floor)
	if err != nil {
		return err
	}
	floorReused := len(results.Fields) == len(floor)
	if err = e.parallel(floor, results, common, "floor", schema); err != nil {
		return err
	}
	routingCandidates := []string{}
	optional := object(e.request.Get("optional_lenses"))
	for _, name := range names(e.request.Get("lenses"))[len(floor):] {
		if object(optional.Get(name)).Get("criterion") == "manager_high_risk" {
			routingCandidates = append(routingCandidates, name)
		}
	}
	var routingDocument any
	var routing *pyjson.Object
	if floorReused && len(routingCandidates) > 0 {
		routingDocument, routing = e.completedRouting(routingCandidates)
	}
	if len(routingCandidates) > 0 && routingDocument == nil {
		routingSchema := pathutil.Join(e.directory, "optional-routing-schema.json")
		if err = reviewprocess.AtomicWrite(routingSchema, []byte(asset("optional_routing_schema.json"))); err != nil {
			return err
		}
		started := time.Now()
		routingInputs, floorResults := pyjson.O(), pyjson.O()
		for _, name := range routingCandidates {
			routingInputs.Set(name, optional.Get(name))
		}
		for _, name := range floor {
			floorResults.Set(name, results.Get(name))
		}
		prompt := render(asset("manager-routing.txt"), map[string]string{"common": common, "routing_inputs": ascii(routingInputs), "floor_results": ascii(floorResults)})
		routingDocument, err = e.call("manager-routing", policy, prompt, "manager", routingSchema, func(value any) (any, error) {
			_, err := reviewprotocol.ValidateOptionalRouting(value, routingCandidates)
			return value, err
		})
		if err != nil {
			return err
		}
		e.addMetric("manager_runtime_seconds", time.Since(started).Seconds())
		routing, err = reviewprotocol.ValidateOptionalRouting(routingDocument, routingCandidates)
		if err != nil {
			return err
		}
	}
	optionalNames, decisions, err := reviewprotocol.SelectOptionalLenses(e.request, results, routing)
	if err != nil {
		return err
	}
	if err = reviewprocess.WriteJSON(pathutil.Join(e.directory, "optional-lens-decisions.json"), decisions, pyjson.Indent, true); err != nil {
		return err
	}
	e.metrics.Set("optional_lens_decisions", decisions)
	savedOptional, err := e.completedLenses(names(optionalNames))
	if err != nil {
		return err
	}
	for _, field := range savedOptional.Fields {
		results.Set(field.Key, field.Value)
	}
	if err = e.parallel(names(optionalNames), results, common, "optional", schema); err != nil {
		return err
	}
	candidates, err := reviewprotocol.ManagerCandidates(results)
	if err != nil {
		return err
	}
	managerSchema := pathutil.Join(e.directory, "manager-schema.json")
	if err = reviewprocess.AtomicWrite(managerSchema, []byte(asset("manager_schema.json"))); err != nil {
		return err
	}
	started := time.Now()
	promptCandidates := make([]any, len(candidates))
	canonicalIDs := make(map[string]string, len(candidates))
	for i, value := range candidates {
		candidate := value.(*pyjson.Object).Copy()
		alias := fmt.Sprintf("C%d", i+1)
		canonicalIDs[alias] = text(candidate, "candidate_id")
		candidate.Set("candidate_id", alias)
		promptCandidates[i] = candidate
	}
	prompt := render(asset("manager.txt"), map[string]string{"common": common, "optional_decisions": ascii(decisions), "candidates": ascii(promptCandidates), "results": ascii(results)})
	value, err = e.call("manager", policy, prompt, "manager", managerSchema, managerValidator(results, candidates, canonicalIDs))
	if err != nil {
		return err
	}
	e.addMetric("manager_runtime_seconds", time.Since(started).Seconds())
	result, err := reviewprotocol.ValidateManagerResult(value, candidates, true)
	if err != nil {
		return err
	}
	result, err = reviewprotocol.NormalizeReviewResult(results, result)
	if err != nil {
		return err
	}
	result, err = reviewprotocol.ValidateManagerResult(result, candidates, true)
	if err != nil {
		return err
	}
	e.metrics.Set("total_runtime_seconds", time.Since(e.started).Seconds())
	resultRaw, err := encoded(result, pyjson.Indent)
	if err != nil {
		return err
	}
	resultRaw = append(resultRaw, '\n')
	if err = reviewprocess.AtomicWrite(pathutil.Join(e.directory, "result.json"), resultRaw); err != nil {
		return err
	}
	outcome, next := completedOutcome(result)
	lensHashes := make(map[string]string, len(results.Fields))
	for _, field := range results.Fields {
		lensHashes[field.Key] = e.artifactHashes[field.Key]
	}
	anchors := &store.ReviewArtifactHashes{Version: 1, Manager: e.artifactHashes["manager"], Lenses: lensHashes}
	if _, err = reviewprocess.ValidateDiff(e.worktree, e.directory, e.request, e.w.stopping); err != nil {
		return err
	}
	job, err := e.w.transition(e.id, e.owner, "running", "publishing", store.ReviewTransition{SHA: pointer(reviewprocess.Digest(resultRaw)), Outcome: pointer(outcome), Next: pointer(next), Artifacts: anchors})
	if err != nil {
		return err
	}
	if job == nil {
		return executionError(reviewprotocol.CodeExecutionOwnershipChanged)
	}
	_ = reviewprocess.PersistMetrics(e.directory, e.metrics, e.attempt)
	return e.w.finishPublication(e.repo, e.issue, e.worktree, job)
}
