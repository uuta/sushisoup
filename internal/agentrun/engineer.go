package agentrun

import (
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyuuid"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

// parseObservation validates the optional out-of-scope note that the runner
// later files as a non-runnable observation Issue (or a comment on
// existing_issue). An absent option yields nil; a malformed one is a usage
// error so the Engineer can resubmit without blocking the run.
func parseObservation(raw string, given bool) (*pyjson.Object, error) {
	if !given {
		return nil, nil
	}
	value, err := pyjson.Decode([]byte(raw))
	input, ok := value.(*pyjson.Object)
	if err != nil || !ok || input == nil {
		return nil, fmt.Errorf("--observation must be a JSON object")
	}
	texts := []string{"summary", "location", "concern", "benefit"}
	for _, f := range input.Fields {
		if !includes(f.Key, append(texts, "existing_issue")...) {
			return nil, fmt.Errorf("--observation has unknown key %q", f.Key)
		}
	}
	result := pyjson.O()
	for _, key := range texts {
		text, ok := input.Get(key).(string)
		if !ok || strip(text) == "" {
			return nil, fmt.Errorf("--observation %s must be a non-empty string", key)
		}
		result.Set(key, strip(text))
	}
	if value, present := input.Lookup("existing_issue"); present {
		number, ok := value.(*big.Int)
		if !ok || number.Sign() <= 0 || !number.IsInt64() {
			return nil, fmt.Errorf("--observation existing_issue must be a positive Issue number")
		}
		result.Set("existing_issue", int(number.Int64()))
	}
	return result, nil
}

func identities(a store.EngineerReport) (ids [4]string, err error) {
	evidence, e := pyjson.DecodeWithOptions(a.Evidence, pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
	if e != nil {
		return ids, e
	}
	details, e := pyjson.Decode(a.Details)
	if e != nil {
		return ids, e
	}
	payload := pyjson.O("base_sha", a.Base, "submitted_head_sha", a.Head, "result_kind", a.Kind, "verification_evidence", evidence, "details", details)
	hash, e := store.CommandHash(payload)
	if e != nil {
		return ids, e
	}
	generation, e := pyuuid.Parse(a.Generation)
	if e != nil {
		return ids, e
	}
	assignment, e := pyuuid.V5(a.Step, generation)
	if e != nil {
		return ids, e
	}
	namespace, e := pyuuid.V5(assignment, hash)
	if e != nil {
		return ids, e
	}
	for i, label := range []string{"engineer-submission", "review-selection-step", "review-selection", "review-execution"} {
		ids[i], err = pyuuid.V5(namespace, label)
		if err != nil {
			return
		}
	}
	return
}
func malformedEngineerResult(err error, errout io.Writer) int {
	fmt.Fprintln(errout, "This format error did not change the run state; correct the arguments and resubmit if the assignment is still current.")
	fmt.Fprintf(errout, "ERROR: Engineer result NOT recorded: %s\n", err)
	return 2
}

func engineerWorktree(dir string) (string, error) {
	tree, err := pathutil.RealPath(dir)
	if err == nil {
		// Getwd can retain a logical path for an unlinked working directory.
		_, err = os.Stat(tree)
	}
	return tree, err
}

func engineer(db Store, report store.EngineerReport, tree string, d Dependencies, n runnotify.Notifier, out, errout io.Writer) int {
	var err error
	deadline := time.Now().Add(d.PendingHandoffTimeout)
	var row *store.EngineerAcknowledgment
	var created bool
	for {
		row, created, err = submitOnce(db, report, tree, d)
		if !reviewprotocol.IsClass(err, reviewprotocol.ClassEngineerHandoffPending) {
			break
		}
		if !time.Now().Before(deadline) {
			err = store.EngineerRejected("handoff is still pending; result NOT recorded; retry after acknowledgment")
			break
		}
		time.Sleep(d.PendingHandoffPollInterval)
	}
	if err != nil {
		detail := class(err)
		switch reviewprotocol.Class(detail) {
		case reviewprotocol.ClassEngineerReportMalformed:
			return malformedEngineerResult(err, errout)
		case reviewprotocol.ClassEngineerReportRejected:
			detail = err.Error()
			blocked, e := db.BlockEngineerRejection(report.RunID, report.Step, report.Generation, err.Error())
			if e != nil {
				fmt.Fprintf(errout, "ERROR: rejection block NOT recorded: %s\n", class(e))
			} else if blocked != nil {
				fmt.Fprintln(errout, "Engineer report rejection durably recorded: status=blocked")
				run, e := db.ReadPMRun(report.RunID)
				if e != nil {
					fmt.Fprintf(errout, "WARN: rejection notification context unavailable: %s\n", class(e))
				} else if run.Status == "blocked" && stringValue(run.BlockReason) == stringValue(blocked.BlockReason) && run.Metadata.Generation == report.Generation && run.Metadata.Assignment != nil && run.Metadata.Assignment.StepID == report.Step {
					if e = n.CommentBlocked(run.Repository, run.Issue, run.RunID, run.BlockReason, run.TaskSource); e != nil {
						fmt.Fprintf(errout, "WARN: rejection notification failed: %s\n", class(e))
					}
				}
			}
		}
		fmt.Fprintf(errout, "ERROR: Engineer result NOT recorded: %s\n", detail)
		return 2
	}
	if created && row.Kind == "blocked" {
		run, e := db.ReadPMRun(report.RunID)
		if e != nil {
			fmt.Fprintf(errout, "WARN: blocker notification context unavailable: %s\n", class(e))
		} else if run.Status == "blocked" && run.Metadata.Generation == row.Generation && run.Metadata.SubmissionID == row.SubmissionID {
			if e = n.CommentBlocked(run.Repository, run.Issue, run.RunID, run.BlockReason, run.TaskSource); e != nil {
				fmt.Fprintf(errout, "WARN: blocker notification failed: %s\n", class(e))
			}
		}
	}
	raw, e := pyjson.Encode(pyjson.O("acknowledged", true, "payload_sha256", row.PayloadSHA256, "replayed", !created, "result_kind", row.Kind, "submission_id", row.SubmissionID), pyjson.ASCII)
	if e != nil {
		fmt.Fprintf(errout, "ERROR: Engineer result NOT recorded: %s\n", class(e))
		return 2
	}
	fmt.Fprintln(out, string(raw))
	return 0
}
func parseEngineerReport(o options, issue int) (store.EngineerReport, error) {
	v := o.values
	note, given := v["observation"]
	observation, err := parseObservation(note, given)
	if err != nil {
		return store.EngineerReport{}, err
	}
	details := pyjson.O()
	if v["summary"] != "" {
		details.Set("summary", strip(v["summary"]))
	}
	if observation != nil {
		details.Set("observation", observation)
	}
	detailsJSON, err := pyjson.Encode(details, pyjson.Unicode)
	if err != nil {
		return store.EngineerReport{}, store.EngineerMalformed("submission evidence must be JSON serializable")
	}
	report := store.EngineerReport{RunID: v["run"], Repo: v["repo"], Issue: issue, Step: v["step"], Generation: v["generation"], Base: v["base-sha"], Head: v["head-sha"], Kind: v["result-kind"], Evidence: []byte(v["verification-evidence"]), Details: detailsJSON}
	return report, report.ValidateArguments()
}

func submitOnce(db Store, a store.EngineerReport, tree string, d Dependencies) (*store.EngineerAcknowledgment, bool, error) {
	a.ActualHead = func() (string, error) { return checked(d, tree) }
	row, created, e := db.SubmitEngineer(a, true)
	if e != nil || row != nil {
		return row, created, e
	}
	run, e := db.ReadPMRun(a.RunID)
	if e != nil {
		return nil, false, e
	}
	step, e := db.EngineerStep(a.Step)
	if e != nil {
		return nil, false, e
	}
	var assigned any
	if step != nil {
		input, e := pyjson.Decode(step.Input)
		if e != nil {
			return nil, false, store.EngineerRejected("current directory is not the launcher's recorded Engineer worktree")
		}
		assigned = obj(input).Get("worktree")
		if assigned == nil && step.Kind == "fix_handoff" {
			planning, e := db.EngineerPlanning(a.RunID, run.Metadata.Generation, false)
			if e != nil {
				return nil, false, e
			}
			if planning != nil && planning.Input.Worktree != nil {
				assigned = *planning.Input.Worktree
			}
		}
	}
	assignedPath, ok := assigned.(string)
	resolved, e := pathutil.RealPath(assignedPath)
	if !ok || e != nil || tree != resolved || filepath.Base(tree) != run.WorktreeBasename {
		return nil, false, store.EngineerRejected("current directory is not the launcher's recorded Engineer worktree")
	}
	git := func(args ...string) (string, error) { return gittext.Text(d.Git, d.Environment, tree, args...) }
	branch, e := git("symbolic-ref", "--quiet", "--short", "HEAD")
	if e != nil {
		return nil, false, e
	}
	branch = strip(branch)
	if branch != run.Branch {
		return nil, false, store.EngineerRejected("current branch does not match the Engineer assignment")
	}
	remote, e := git("remote", "get-url", "origin")
	if e != nil {
		return nil, false, e
	}
	if !gh.SameRepository(gh.RemoteRepository(strip(remote)), a.Repo) {
		return nil, false, store.EngineerRejected("worktree origin does not match the assigned repository")
	}
	if _, e = git("merge-base", "--is-ancestor", a.Base, a.Head); e != nil {
		return nil, false, store.EngineerRejected("submitted HEAD does not descend from the assignment base SHA")
	}
	if a.Kind == "candidate" {
		if step.EffectState == "applying" && step.Generation == a.Generation {
			return nil, false, reviewprotocol.NewError(reviewprotocol.ClassEngineerHandoffPending, "engineer handoff acknowledgment is pending")
		}
		meta := run.Metadata
		assignment := meta.Assignment
		result, _ := pyjson.Decode(step.Result)
		status := "fixing"
		if step.Kind == "planning" {
			status = "engineering"
		}
		if meta.Generation != a.Generation || assignment == nil || assignment.StepID != a.Step || assignment.Generation != a.Generation || (assignment.BaseSHA == nil || *assignment.BaseSHA != a.Base) || run.Status != status || run.PRNumber != nil || step.State != "completed" || step.EffectState != "applied" || obj(result).Get("action") != "handoff_engineer" {
			return nil, false, store.EngineerRejected("candidate coordinates do not match the current acknowledged assignment")
		}
		release, e := lockRefs(d, tree, branch, a.Head)
		if e != nil {
			return nil, false, e
		}
		defer release()
		a.IDs, e = identities(a)
		if e != nil {
			return nil, false, e
		}
		input, e := prepareCandidate(db, a, run, tree, d)
		if e != nil {
			return nil, false, e
		}
		if input.Get("head_sha") != a.Head {
			return nil, false, store.EngineerRejected("submitted HEAD changed while preparing the immutable review input")
		}
		a.Input, e = pyjson.Encode(input, pyjson.Canonical)
		if e != nil {
			return nil, false, e
		}
	} else {
		a.IDs, e = identities(a)
		if e != nil {
			return nil, false, e
		}
	}
	return db.SubmitEngineer(a, false)
}
