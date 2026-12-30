package pmservice

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyshlex"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/pyuuid"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

const (
	claudeEngineerAutoCompactWindow    = 300000
	codexEngineerAutoCompactTokenLimit = 300000
)

//go:embed assets/completion.txt
var completionTemplate string

func completion(run *store.PMRun, wt, id string, base any, binary string) (string, error) {
	generation, err := pyuuid.Parse(run.Metadata.Generation)
	if err != nil {
		return "", err
	}
	id, err = pyuuid.Parse(id)
	if err != nil {
		return "", err
	}
	if !pyjson.Truthy(base) {
		base = "<assignment-base-sha>"
		if assignment := run.Metadata.Assignment; assignment != nil && assignment.BaseSHA != nil {
			base = *assignment.BaseSHA
		}
	}
	baseSHA, ok := base.(string)
	if !ok {
		baseSHA = "<assignment-base-sha>"
	}
	prefix := pyshlex.Join([]string{binary, "engineer-result", "--run", run.RunID, "--step", id, "--generation", generation, "--base-sha", baseSHA}) + " --head-sha " + store.CurrentEngineerHead
	evidence := ` --verification-evidence '<JSON object with commands, outcomes, and evidence paths>'`
	observationTarget := "Submit the observation without looking up issues or supplying existing_issue."
	if run.HasWritableIssue() {
		observationTarget = "First list every open candidate (this paginates; do not cap the count) with " +
			"`gh api --paginate 'repos/" + run.Repository + "/issues?labels=observation&state=open&per_page=100' --jq " +
			`'.[] | select(.pull_request == null) | "\(.number) \(.title)"'` + "`; " +
			`when one already covers the same point, add "existing_issue": <its number> to the JSON.` +
			" The runner comments only on an open Issue labeled observation."
	}
	return strings.NewReplacer("{{command}}", prefix+" --result-kind candidate"+evidence, "{{blocked_command}}", prefix+" --result-kind blocked"+evidence, "{{worktree}}", wt, "{{branch}}", run.Branch, "{{step}}", id, "{{generation}}", generation, "{{base}}", baseSHA, "{{default_contract}}", pmprotocol.DefaultContract(), "{{observation_target}}", observationTarget).Replace(completionTemplate), nil
}
func engineerArgv(policy []string, worktree string) ([]string, error) {
	engine, model, effort := policy[0], policy[1], policy[2]
	switch engine {
	case "codex":
		return []string{"-m", model, "-c", `model_reasoning_effort="` + effort + `"`, "-c", "check_for_update_on_startup=false", "-c", "model_auto_compact_token_limit=" + strconv.Itoa(codexEngineerAutoCompactTokenLimit), "-c", `model_auto_compact_token_limit_scope="total"`, "-a", "never", "-s", "danger-full-access"}, nil
	case "opencode":
		return []string{"--standalone", "--auto"}, nil
	case "agy":
		settings := pyjson.O("altScreenMode", "never", "enableTerminalSandbox", false, "artifactReviewPolicy", "always-proceed", "notifications", false, "showFeedbackSurvey", false, "trustedWorkspaces", []string{worktree})
		raw, err := pyjson.Encode(settings, pyjson.CompactASCII)
		if err != nil {
			return nil, err
		}
		argv := []string{"--model", model}
		if effort != "default" {
			argv = append(argv, "--effort", effort)
		}
		return append(argv, "--dangerously-skip-permissions", "--settings", string(raw)), nil
	case "claude":
		settings := pyjson.O("tui", "default", "skipDangerousModePermissionPrompt", true, "sandbox", pyjson.O("enabled", false), "env", pyjson.O("DISABLE_AUTOUPDATER", "1", "CLAUDE_CODE_DISABLE_ALTERNATE_SCREEN", "1", "CLAUDE_CODE_EFFORT_LEVEL", effort, "CLAUDE_CODE_AUTO_COMPACT_WINDOW", strconv.Itoa(claudeEngineerAutoCompactWindow)))
		raw, err := pyjson.Encode(settings, pyjson.CompactASCII)
		if err != nil {
			return nil, err
		}
		return []string{"--model", model, "--effort", effort, "--dangerously-skip-permissions", "--no-chrome", "--settings", string(raw)}, nil
	default:
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "unsupported Engineer engine")
	}
}

// engineerConfig keeps the standalone configuration outside the worktree, even
// when TMPDIR points into it. Keep the file for the running Engineer's lifetime.
func engineerConfig(policy []string) (string, error) {
	if policy[0] != "opencode" {
		return "", nil
	}
	raw, err := pyjson.Encode(pyjson.O("update", "disable", "agents", pyjson.O("build", pyjson.O("model", policy[1]+"#"+policy[2]))), pyjson.CompactASCII)
	if err != nil {
		return "", err
	}
	file, err := os.CreateTemp("/tmp", "sushisoup-opencode-*.json")
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(raw)
	closeErr := file.Close()
	if err = errors.Join(writeErr, closeErr); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

// handoffItems preserves dict.get(key, []) and Python iteration for saved inputs.
func handoffItems(source *pyjson.Object, key string) ([]any, error) {
	value, exists := source.Lookup(key)
	if !exists {
		return nil, nil
	}
	switch value := value.(type) {
	case []any:
		return value, nil
	case *pyjson.Object:
		items := make([]any, 0, len(value.Fields))
		for _, field := range value.Fields {
			items = append(items, field.Key)
		}
		return items, nil
	case string:
		items := []any{}
		for _, r := range value {
			items = append(items, string(r))
		}
		return items, nil
	default:
		return nil, reviewprotocol.NewError(reviewprotocol.ClassTypeError, "handoff field is not iterable")
	}
}
func handoffText(job *store.PMStep) (string, error) {
	source := protocolDocument(job.Input)
	var result string
	if job.Kind == "planning" {
		title, url := any(""), any("")
		if v, ok := source.Lookup("issue_title"); ok {
			title = v
		}
		if v, ok := source.Lookup("issue_url"); ok {
			url = v
		}
		contract := source.Get("issue_contract")
		if !pyjson.Truthy(contract) {
			contract = ""
		}
		s, ok := contract.(string)
		if !ok {
			return "", reviewprotocol.NewError(reviewprotocol.ClassTypeError, "issue_contract must be a string")
		}
		result = pyjson.Str(title) + "\n" + pyjson.Str(url) + "\n\n" + s
	} else {
		sections := []string{}
		for _, key := range []string{"source_review_status", "blocker_kind", "review_summary"} {
			sections = append(sections, key+":\n"+pyjson.Str(source.Get(key)))
		}
		sections = append(sections, "must_fix:")
		findings, err := handoffItems(source, "must_fix")
		if err != nil {
			return "", err
		}
		for _, value := range findings {
			finding, ok := value.(*pyjson.Object)
			if !ok {
				return "", reviewprotocol.NewError(reviewprotocol.ClassAttributeError, "finding has no items")
			}
			for _, f := range finding.Fields {
				sections = append(sections, f.Key+":\n"+pyjson.Str(f.Value))
			}
		}
		sections = append(sections, "verification:")
		verification, err := handoffItems(source, "verification")
		if err != nil {
			return "", err
		}
		for _, value := range verification {
			line, ok := value.(string)
			if !ok {
				return "", reviewprotocol.NewError(reviewprotocol.ClassTypeError, "verification entry must be a string")
			}
			sections = append(sections, line)
		}
		result = strings.Join(sections, "\n\n")
	}
	instructions := protocolDocument(job.Result).Get("instructions")
	if !pyjson.Truthy(instructions) {
		instructions = ""
	}
	s, ok := instructions.(string)
	if !ok {
		return "", reviewprotocol.NewError(reviewprotocol.ClassTypeError, "instructions must be a string")
	}
	return result + "\n\nPM supplements:\n" + s, nil
}
func (w *worker) handoff(cfg config.Repository, run *store.PMRun, job *store.PMStep, instructions string) (herdr.Delivery, error) {
	wt, err := pathutil.RealPath(worktree(cfg, run))
	if err != nil {
		return herdr.Delivery{}, err
	}
	policy := run.EngineerPolicy()
	session := ""
	if run.Session != nil {
		session = *run.Session
	}
	gateway, err := w.d.NewHerdr(session, policy[0], w.serviceCwd)
	if err != nil {
		return herdr.Delivery{}, err
	}
	id := job.ID
	rewrite := run.Rewrite != nil && run.Rewrite.StepID == id && run.Status == "fixing"
	receipt := run.Metadata.Delivery
	if receipt.StepID == id && (receipt.State == "pending" || receipt.State == "uncertain") {
		return herdr.Delivery{}, herdr.Failure(herdr.ClassDeliveryUncertain, "Earlier Engineer submission may have happened; inspect before retry", nil)
	}
	var identity herdr.SessionIdentity
	if run.Binding.Bound() {
		identity, err = run.Binding.Identity()
		if err != nil {
			return herdr.Delivery{}, err
		}
	} else {
		if run.Metadata.EngineerBackend != "herdr" || (run.Status != "claimed" && !rewrite) || run.Metadata.Assignment != nil {
			return herdr.Delivery{}, herdr.Failure(herdr.ClassLegacyIdentity, "Legacy Engineer has no Herdr identity; inspect/finish manually", nil)
		}
		if info, e := os.Stat(wt); e != nil || !info.IsDir() {
			return herdr.Delivery{}, herdr.Failure(herdr.ClassDeliveryNotAttempted, "issue worktree is missing before Engineer handoff", nil)
		}
		root, e := pathutil.RealPath(cfg.MainCheckout())
		if e != nil {
			return herdr.Delivery{}, e
		}
		opened, e := gateway.Open(wt, root)
		if e != nil {
			return herdr.Delivery{}, e
		}
		if rewrite && !opened.Created {
			return herdr.Delivery{}, herdr.Failure(herdr.ClassCreationAmbiguous, "Rewrite requires a confirmed fresh Engineer workspace", nil)
		}
		identity = opened.Identity
		receipt = store.DeliveryReceipt{StepID: id, State: "created", StartAttempted: new(false)}
		policy, err = w.db.PMRecordTerminal(run, id, &identity, &receipt)
		if err != nil {
			durable, e := w.db.ReadPMRun(run.RunID)
			if e != nil {
				return herdr.Delivery{}, e
			}
			if !durable.Binding.Bound() {
				if e = gateway.Rollback(opened); e != nil {
					return herdr.Delivery{}, e
				}
			}
			return herdr.Delivery{}, err
		}
	}
	gateway, err = w.d.NewHerdr(identity.Session, policy[0], w.serviceCwd)
	if err != nil {
		return herdr.Delivery{}, err
	}
	if receipt.State == "created" && receipt.StartAttempted != nil && !*receipt.StartAttempted {
		err = func() error {
			argv, e := engineerArgv(policy, wt)
			if e != nil {
				return e
			}
			configPath, e := engineerConfig(policy)
			if e != nil {
				return e
			}
			if e := gateway.PrepareBoundEnvironment(identity, run.RunnerID, run.MachineID, configPath); e != nil {
				return e
			}
			receipt.StartAttempted = new(true)
			receipt.State = "starting"
			if _, e := w.db.PMRecordTerminal(run, id, nil, &receipt); e != nil {
				return e
			}
			return gateway.StartBound(identity, argv)
		}()
		if err != nil {
			var delivery *herdr.Error
			if errors.As(err, &delivery) && delivery.NotAttempted() {
				if delivery.IsClass(herdr.ClassStartNotAttempted) {
					receipt.StartAttempted = new(false)
					receipt.State = "created"
				}
				evidence, e := herdr.DeliveryEvidence(delivery.Evidence)
				if e != nil {
					return herdr.Delivery{}, e
				}
				receipt.Error, receipt.Reason, receipt.Delivery = delivery.Code, delivery.Error(), evidence
				if _, e := w.db.PMRecordTerminal(run, id, nil, &receipt); e != nil {
					return herdr.Delivery{}, e
				}
			}
			return herdr.Delivery{}, err
		}
	}
	binary := w.d.Binary
	if binary == nil {
		binary = func() (string, error) {
			home, err := w.d.Home()
			return pathutil.Join(home, ".local/share/sushisoup/bin/sushisoup"), err
		}
	}
	program, err := binary()
	if err != nil {
		return herdr.Delivery{}, err
	}
	contract, err := completion(run, wt, id, protocolDocument(job.Input).Get("base_sha"), program)
	if err != nil {
		return herdr.Delivery{}, err
	}
	if !run.HasWritableIssue() {
		contract = "\n\n" + run.TaskSource.ExternalTaskInstructions(run.RunID) + "\n" + contract
		if job.Kind != "planning" && !rewrite {
			instructions = run.ExternalTaskPrompt() + instructions
		}
	}
	prompt, err := reviewprocess.InteractiveProviderPrompt(w.tipsCheckout, strings.TrimRightFunc(instructions, pytext.Space)+contract, policy[0])
	if err != nil {
		return herdr.Delivery{}, err
	}
	delivery, err := gateway.DeliverBound(identity, prompt)
	if err != nil {
		var failure *herdr.Error
		if errors.As(err, &failure) {
			state := "not_attempted"
			if failure.IsClass(herdr.ClassDeliveryUncertain) {
				state = "uncertain"
			}
			evidence, e := herdr.DeliveryEvidence(failure.Evidence)
			if e != nil {
				return herdr.Delivery{}, e
			}
			receipt = store.DeliveryReceipt{StepID: id, State: state, Error: failure.Code, Reason: failure.Error(), Delivery: evidence}
			if _, e := w.db.PMRecordTerminal(run, id, nil, &receipt); e != nil {
				return herdr.Delivery{}, e
			}
		}
		return herdr.Delivery{}, err
	}
	receipt = store.DeliveryReceipt{StepID: id, State: "delivered", Delivery: delivery}
	_, err = w.db.PMRecordTerminal(run, id, nil, &receipt)
	return delivery, err
}

const rewriteInstruction = "Implement the issue from the base. Choose one coherent design that satisfies the issue and avoids these defects; do not add a second parser or validator beside an existing one when one shared path can serve, and do not introduce limits or mechanisms that neither the issue nor these defects require. Do not inspect or reuse commits from the earlier discarded attempt on this branch."

func rewritePrompt(plan *store.RewritePlan) string {
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "%s\n%s\n\n%s\n\nAccepted defects to avoid:\n", plan.Title, plan.URL, plan.Contract)
	for _, finding := range plan.Defects {
		fmt.Fprintf(&prompt, "\n- %s\n  %s\n", finding.Title, finding.Description)
	}
	return prompt.String() + "\n" + rewriteInstruction
}

func (w *worker) prepareRewrite(cfg config.Repository, run *store.PMRun, job *store.PMStep, recovering bool) (*store.PMRun, string, error) {
	plan, err := w.db.PMRewritePlan(run, job)
	if err != nil {
		return nil, "", err
	}
	// The restore reservation precedes Git advancement. The completed rewrite
	// event precedes opening the replacement, so any later interruption needs
	// inspection instead of replaying terminal creation or prompt delivery.
	if recovering && (plan.ReservedRestore.RestoreSHA == "" || plan.RestoreSHA != "" || run.Metadata.Delivery.StepID == job.ID) {
		return nil, "", runtimeError("rewrite restart cannot prove it stopped before the fresh Engineer handoff")
	}
	if plan.RestoreSHA == "" {
		identity, err := run.Binding.Identity()
		if err != nil {
			return nil, "", err
		}
		wt, err := pathutil.RealPath(worktree(cfg, run))
		if err != nil {
			return nil, "", err
		}
		gateway, err := w.d.NewHerdr(identity.Session, run.EngineerPolicy()[0], w.serviceCwd)
		if err != nil {
			return nil, "", err
		}
		snapshot, err := gateway.WorkspaceSnapshot()
		if err != nil {
			return nil, "", err
		}
		closed, reason, err := gateway.CloseBoundWorkspace(identity, wt, snapshot)
		if err != nil {
			return nil, "", fmt.Errorf("old Engineer workspace close is unconfirmed: %w", err)
		}
		if closed != "closed" && closed != "absent" {
			return nil, "", fmt.Errorf("old Engineer workspace close is unconfirmed (%s): %s", closed, reason)
		}
		git := basesync.Runner{Git: w.d.Git, Environment: w.d.Environment}
		runID := ""
		if !run.HasWritableIssue() {
			runID = run.RunID
		}
		restore, err := git.RestoreBaseTree(wt, run.ParentBranch, "origin", run.Branch, cfg.DefaultBranch, plan.InitialBase, plan.HeadSHA, job.ID, plan.ReservedRestore, func(restore basesync.RestoreOutcome) error {
			return w.db.PMReserveRestore(run, job, restore)
		}, runID)
		if err != nil {
			return nil, "", err
		}
		run, err = w.db.PMRecordRewrite(run, job, closed, restore)
		if err != nil {
			return nil, "", err
		}
		plan.RestoreSHA = restore.RestoreSHA
	}
	input := protocolDocument(job.Input).Copy()
	input.Set("base_sha", plan.RestoreSHA)
	job.Input, err = pyjson.EncodeEvidence(input, pyjson.Unicode)
	if err != nil {
		return nil, "", err
	}
	return run, rewritePrompt(plan), nil
}

func (w *worker) apply(cfg config.Repository, run *store.PMRun, job *store.PMStep) (bool, error) {
	if run.Metadata.Mode != "finite_steps" {
		return false, runtimeError("refusing to apply a finite step to a legacy run")
	}
	if job.State != "completed" || job.EffectState == "applied" || job.EffectState == "uncertain" {
		return false, nil
	}
	id, kind := job.ID, job.Kind
	recovering := job.EffectState == "applying"
	input := protocolDocument(job.Input)
	rewrite := kind == "fix_handoff" && input.Get("rewrite") == true
	var recoveredPR *gh.ResidualPR
	if recovering {
		if kind == "pr_preparation" && text(input, "review_status") == "residual" {
			var err error
			recoveredPR, err = w.db.PMRecoverResidualPR(run, job)
			if err != nil {
				if errorCode(err) == "residual_issue_not_attempted" {
					return false, prePR("residual_issue_not_attempted", "the previous gh issue create process did not start")
				}
				return false, err
			}
		} else if !rewrite && (kind == "planning" || kind == "fix_handoff" || kind == "pr_preparation") {
			_, err := w.db.PMBlock(id, "External "+kind+" effect may already have started for finite PM step "+id[:12]+"; inspect its durable process identity and external reality before any retry.", kind+"_effect_uncertain", true, nil)
			return true, err
		}
	} else {
		claimed, err := w.db.PMBeginEffect(id)
		if err != nil || claimed == nil {
			return false, err
		}
		job = claimed
	}
	result := protocolDocument(job.Result)
	action := text(result, "action")
	switch {
	case action == "human_attention":
		reason, ok := result.Get("human_attention_reason").(string)
		if !ok || pytext.Strip(reason) == "" {
			return false, runtimeError("finite PM step omitted its human-attention reason")
		}
		return true, w.db.PMFinishHuman(id, pytext.Strip(reason))
	case kind == "triage":
		shared := protocolDocument(job.Input).Copy()
		shared.Set("triage_summary", result.Get("summary"))
		child := ""
		if action == "fix" {
			child = "fix_handoff"
			if head := shared.Get("head_sha"); pyjson.Truthy(head) {
				shared.Set("base_sha", head)
			}
		} else if action == "prepare_pr" {
			child = "pr_preparation"
		} else {
			return false, runtimeError("unsupported triage action " + pyjson.Repr(action))
		}
		raw, err := pyjson.EncodeEvidence(shared, pyjson.Unicode)
		if err != nil {
			return false, err
		}
		return true, w.db.PMFinishTriage(run.RunID, job.ID, child, raw)
	case kind == "review_selection" && action == "select_review":
		return true, w.db.PMFinishSelection(run.RunID, job, w.observeEngineerSession(run))
	case action == "handoff_engineer":
		var instructions string
		var err error
		if rewrite {
			run, instructions, err = w.prepareRewrite(cfg, run, job, recovering)
			if err != nil {
				_, err = w.db.PMBlock(id, "Inspect the base rewrite and Engineer workspace before retrying. "+err.Error(), "local_review_rewrite_incomplete", true, nil)
				return true, err
			}
		} else {
			instructions, err = handoffText(job)
			if err != nil {
				return false, err
			}
		}
		delivery, err := w.handoff(cfg, run, job, instructions)
		if err != nil {
			return false, err
		}
		return w.db.PMFinishEngineer(id, job.Generation, delivery.InspectionBlocker)
	case action == "open_pr":
		if kind != "pr_preparation" || job.SourceReviewID == "" {
			return false, runtimeError("open_pr requires an authorized PR-preparation step")
		}
		var number int
		if recoveredPR != nil {
			err := w.verifyResidualPR(worktree(cfg, run), *recoveredPR)
			if err != nil {
				return false, &reviewprotocol.Error{Code: "residual_pr_revalidation_failed", Message: err.Error(), Uncertain: true}
			}
			number = recoveredPR.Number
		} else {
			var err error
			number, err = w.preparePR(cfg, run, job)
			if err != nil {
				return false, err
			}
		}
		if err := w.db.PMFinishPR(id, number); err != nil {
			return true, err
		}
		w.fileObservation(run)
		return true, nil
	default:
		return false, runtimeError("unsupported finite PM effect " + pyjson.Repr(action))
	}
}

func (w *worker) observeEngineerSession(run *store.PMRun) *store.EngineerSessionObservation {
	identity, err := run.Binding.Identity()
	if err != nil {
		return nil
	}
	engine := run.EngineerPolicy()[0]
	gateway, err := w.d.NewHerdr(identity.Session, engine, w.serviceCwd)
	if err != nil {
		return nil
	}
	sessionID, err := gateway.ObserveBoundSession(identity)
	if err != nil || sessionID == "" {
		return nil
	}
	return &store.EngineerSessionObservation{Identity: identity, Engine: engine, SessionID: sessionID}
}
