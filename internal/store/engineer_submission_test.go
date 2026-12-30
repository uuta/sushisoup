package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const submissionStep = "4bc248c1-2bf1-420e-b4c5-6b3b7c93d827"

func seedEngineerSubmission(t *testing.T, s *Store, existing bool) engineerSubmission {
	t.Helper()
	if !existing {
		_, err := s.AcquireClaim(context.Background(), launcherClaim(t, s, 1))
		require.NoError(t, err)
	}
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	generation := pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation"))
	a := engineerSubmission{RunID: testRunID(t, s, "o/r", 1), Repo: "o/r", Issue: 1, Step: submissionStep, Generation: generation, Base: strings.Repeat("a", 40), Head: strings.Repeat("b", 40), Kind: "candidate", Evidence: pyjson.O("commands", []any{"fixture check"}, "outcomes", []any{"passed"}), Details: pyjson.O(), IDs: [4]string{"71990bd6-b087-449a-9be4-540b94275a10", "71990bd6-b087-449a-9be4-540b94275a11", "71990bd6-b087-449a-9be4-540b94275a12", "71990bd6-b087-449a-9be4-540b94275a13"}}
	a.ActualHead = func() (string, error) { return a.Head, nil }
	standard, _ := reviewprotocol.Specification(reviewprotocol.Standard)
	light, _ := reviewprotocol.Specification(reviewprotocol.Lightweight)
	a.Input = pyjson.O("contract", "Fixture contract", "verification", "fixture check passed", "diff", "exact patch", "head_sha", a.Head, "lenses", []any{"requirements", "correctness", "security"}, "optional_lenses", pyjson.O(), "dropped_lenses", pyjson.O("reuse", "not selected", "resilience", "not selected", "concurrency", "not selected"), "profile_options", pyjson.O(reviewprotocol.Standard, standard, reviewprotocol.Lightweight, light), "profile_assessment", pyjson.O("profile", reviewprotocol.Lightweight, "reason", "bounded change"), "profile_context", pyjson.O())
	launcherExec(t, s, `UPDATE agent_runs SET status='engineering',pr_number=NULL,metadata=metadata||jsonb_build_object('engineer_assignment',jsonb_build_object('step_id',$1::text,'generation',$2::text,'base_sha',$3::text,'review_execution_id',metadata->'review_execution_id'))`, a.Step, generation, a.Base)
	launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at) SELECT $1::uuid,run_id,$2::uuid,'planning','claim:'||$2::text,repeat('0',64),jsonb_build_object('base_sha',$3::text),'completed','{"action":"handoff_engineer"}',repeat('0',64),now(),'applied',now()+interval '1 hour' FROM agent_runs`, a.Step, generation, a.Base)
	return a
}
func engineerCount(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	require.NoError(t, s.conn.QueryRow(reviewContext, "SELECT count(*) FROM "+table).Scan(&n))
	return n
}

// app.pm_steps.record_engineer_submission: SQL projections and block reasons are frozen literals.
func TestEngineerSubmission(t *testing.T) {
	for _, kind := range []string{"candidate", "blocked", "failure", "uncertainty"} {
		t.Run("commands-engineer-"+kind, func(t *testing.T) {
			s, _ := testStore(t)
			a := seedEngineerSubmission(t, s, false)
			a.Kind = kind
			if kind != "candidate" {
				a.Details.Set("summary", "  Fixture blocker\u3000")
			}
			report := EngineerReport{RunID: a.RunID, Repo: a.Repo, Issue: a.Issue, Step: a.Step, Generation: a.Generation, Base: a.Base, Head: a.Head,
				Kind: a.Kind, Evidence: fixtureProtocol(t, a.Evidence), Details: fixtureProtocol(t, a.Details),
				Input: fixtureProtocol(t, a.Input), IDs: a.IDs, ActualHead: a.ActualHead}
			ack, created, err := s.SubmitEngineer(report, false)
			require.NoError(t, err)
			require.True(t, created)
			require.Equal(t, a.IDs[0], ack.SubmissionID)
			require.Equal(t, kind, ack.Kind)
			// app.pm_steps.canonical_bytes: independently encode and hash the persisted payload.
			row, err := reviewOne(s.conn, "SELECT * FROM engineer_submissions WHERE submission_id=$1", ack.SubmissionID)
			require.NoError(t, err)
			payload := pyjson.O()
			for _, key := range []string{"agent_run_id", "pm_step_execution_id", "run_generation", "base_sha", "submitted_head_sha", "result_kind", "verification_evidence", "details"} {
				payload.Set(key, row.Get(key))
			}
			raw, err := pyjson.Encode(payload, pyjson.Canonical)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), ack.PayloadSHA256)
			run, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			if kind == "candidate" {
				require.Equal(t, "engineering", run.Get("status"))
				require.Equal(t, 1, engineerCount(t, s, "review_workflow_selections"))
				require.Zero(t, engineerCount(t, s, "review_executions"))
			} else {
				prefix := map[string]string{"blocked": "", "failure": "Engineer reported failure: ", "uncertainty": "Engineer writer outcome is uncertain: "}[kind]
				require.Equal(t, "blocked", run.Get("status"))
				require.Equal(t, prefix+"Fixture blocker", run.Get("block_reason"))
				require.Nil(t, run.Get("locked_by"))
				require.Nil(t, run.Get("lease_until"))
				require.Equal(t, a.IDs[0], reviewObject(run.Get("metadata")).Get("engineer_submission_id"))
				require.Zero(t, engineerCount(t, s, "review_workflow_selections"))
			}
			t.Run("replay", func(t *testing.T) {
				report.ActualHead = func() (string, error) { t.Fatal("replay inspected git"); return "", nil }
				report.Input = nil
				replay, created, err := s.SubmitEngineer(report, true)
				require.NoError(t, err)
				require.False(t, created)
				require.Equal(t, ack, replay)
				require.Equal(t, 1, engineerCount(t, s, "engineer_submissions"))
				report.Details = []byte(`{"summary":"changed payload"}`)
				_, _, err = s.SubmitEngineer(report, true)
				require.EqualError(t, err, "this Engineer assignment already has a different submission")
				blocked, err := s.blockEngineerRejection(testRunID(t, s, a.Repo, a.Issue), a.Step, a.Generation, "different payload")
				require.NoError(t, err)
				require.Nil(t, blocked)
			})
		})
	}
}

func TestEngineerConsumer(t *testing.T) {
	for _, name := range []string{"standard", "lightweight", "applying", "input-changed", "selection-input-changed"} {
		t.Run("pm-selection-"+name, func(t *testing.T) {
			profile := reviewprotocol.Standard
			if name == "lightweight" {
				profile = reviewprotocol.Lightweight
			}
			s, _ := testStore(t)
			a := seedEngineerSubmission(t, s, false)
			_, _, err := s.submitEngineer(a, false)
			require.NoError(t, err)
			result := pyjson.O("action", "select_review", "workflow_identifier", "noninteractive", "workflow_version", "v1", "configuration", pyjson.O("profile", profile), "summary", "Fixture selected", "human_attention_reason", nil)
			raw, err := pyjson.Encode(result, pyjson.Canonical)
			require.NoError(t, err)
			launcherExec(t, s, `UPDATE pm_step_executions SET state='completed',result=$1::jsonb,result_sha256=repeat('0',64),completed_at=now(),effect_state='pending' WHERE step_execution_id=$2`, string(raw), a.IDs[1])
			job, err := s.pmBeginEffect(a.IDs[1])
			require.NoError(t, err)
			require.NotNil(t, job)
			if name == "applying" {
				// app.finite_orchestration.apply_completed_step: applying selection is resumable.
				again, err := s.pmBeginEffect(a.IDs[1])
				require.NoError(t, err)
				require.Nil(t, again)
			}
			if name == "selection-input-changed" {
				// Inject persisted corruption in this test-owned DB, then restore its write guard.
				launcherExec(t, s, `ALTER TABLE review_workflow_selections DISABLE TRIGGER review_workflow_selections_immutable; UPDATE review_workflow_selections SET review_input=jsonb_set(review_input,'{contract}','"Changed contract"'); ALTER TABLE review_workflow_selections ENABLE TRIGGER review_workflow_selections_immutable`)
			}
			if name == "input-changed" || name == "selection-input-changed" {
				if name == "input-changed" {
					launcherExec(t, s, `UPDATE pm_step_executions SET input=jsonb_set(input,'{review_input_sha256}',to_jsonb(repeat('a',64))) WHERE step_execution_id=$1`, a.IDs[1])
				}
				// app.pm_steps.finish_review_selection_effect: reject before dispatch, atomically.
				require.EqualError(t, s.PMFinishSelection(testRunID(t, s, "o/r", 1), fixturePMRow[PMStep](t, job), nil), "persisted review selection input changed")
				require.Zero(t, engineerCount(t, s, "review_executions"))
				var unchanged bool
				require.NoError(t, s.conn.QueryRow(reviewContext, `SELECT selected_at IS NULL AND dispatched_at IS NULL FROM review_workflow_selections`).Scan(&unchanged))
				require.True(t, unchanged)
				return
			}
			require.NoError(t, s.PMFinishSelection(testRunID(t, s, "o/r", 1), fixturePMRow[PMStep](t, job), nil))
			step, err := s.engineerStep(a.IDs[1])
			require.NoError(t, err)
			require.Equal(t, "applied", step.Get("effect_state"))
			execution, err := s.ReviewCurrent(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.NotNil(t, execution)
			// app.review_executions.selected_request: dispatch preserves candidate and exact HEAD.
			require.Equal(t, "queued", execution.State)
			require.Equal(t, a.IDs[0], *execution.CandidateSubmissionID)
			require.Equal(t, a.Head, execution.HeadSHA)
			selected, err := s.ReviewSelected(execution.ExecutionID, execution.CandidateSubmissionID)
			require.NoError(t, err)
			require.NotNil(t, selected)
			input, err := pyjson.Decode(selected.Input)
			require.NoError(t, err)
			request, err := reviewprotocol.ResolveRequest(reviewObject(input), selected.Configuration.ProtocolObject())
			require.NoError(t, err)
			encoded, err := pyjson.Encode(request, pyjson.Canonical)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(encoded)), execution.RequestSHA256)
			require.Equal(t, profile, reviewObject(request.Get("review_profile")).Get("profile"))
			require.Equal(t, 1, engineerCount(t, s, "review_executions"))
		})
	}
}

func TestEngineerFences(t *testing.T) {
	for _, tc := range []struct{ name, sql, reason string }{
		{"commands-engineer-reject-stale-generation", `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}','"71990bd6-b087-449a-9be4-540b94275aff"')`, "stale engineer generation"},
		{"commands-engineer-ownership-legacy", "", "refusing to mix legacy and finite orchestration"},
		{"commands-engineer-ownership-runner", `UPDATE agent_runs SET runner_id='other'`, "finite orchestration run belongs to another runner"},
		{"commands-engineer-ownership-machine", `UPDATE agent_runs SET machine_id='other'`, "finite orchestration run belongs to another runner"},
		{"commands-engineer-fence-pending-applied", `UPDATE pm_step_executions SET effect_state='applying'`, "engineer handoff acknowledgment is pending"},
		{"commands-supervisor-unacknowledged", `UPDATE pm_step_executions SET effect_state='pending'`, "engineer handoff is not acknowledged"},
		{"commands-engineer-fence-superseded", `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at,enqueued_at) SELECT '71990bd6-b087-449a-9be4-540b94275aff',agent_run_id,run_generation,step_kind,'new',input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at,now()+interval '1 second' FROM pm_step_executions`, "superseded or invalid engineer handoff"},
		{"commands-engineer-fence-run-not-current", `UPDATE agent_runs SET status='reviewing'`, "engineer assignment has advanced"},
		{"commands-engineer-fence-review-identity-mismatch", `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{engineer_assignment,review_execution_id}','"71990bd6-b087-449a-9be4-540b94275aff"')`, "engineer assignment has advanced"},
		{"commands-engineer-fence-assignment-base-mismatch", `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{engineer_assignment,base_sha}',to_jsonb(repeat('f',40)))`, "base SHA does not match the Engineer assignment"},
		{"commands-supervisor-assignment-extra", `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{engineer_assignment,extra}','true')`, "engineer assignment has advanced"},
		{"commands-supervisor-assignment-missing", `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{engineer_assignment}',(metadata->'engineer_assignment')-'review_execution_id')`, "engineer assignment has advanced"},
		{"commands-supervisor-in-lock-head", "", "submitted HEAD changed before durable acknowledgment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			legacy := tc.name == "commands-engineer-ownership-legacy"
			if legacy {
				launcherExec(t, s, `INSERT INTO agent_runs(repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,worktree_basename,tmux_window,metadata) VALUES ('o/r',1,'main','feat/1','engineering',$1,$2,'1','test','{"orchestration_mode":"legacy_pm","orchestration_generation":"d81cb84c-803b-4e70-835a-99702c108cac"}')`, s.Identity.Runner, s.Identity.Machine)
			}
			a := seedEngineerSubmission(t, s, legacy)
			if tc.sql != "" {
				launcherExec(t, s, tc.sql)
			} else if !legacy {
				a.ActualHead = func() (string, error) { return strings.Repeat("c", 40), nil }
			}
			before, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			_, created, err := s.submitEngineer(a, false)
			require.EqualError(t, err, tc.reason)
			require.False(t, created)
			require.Zero(t, engineerCount(t, s, "engineer_submissions"))
			require.Zero(t, engineerCount(t, s, "review_workflow_selections"))
			after, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(before, after))
		})
	}
}

func TestEngineerRejection(t *testing.T) {
	for _, name := range []string{"rejection", "superseded", "failed-handoff", "run-not-current", "review-identity-mismatch", "assignment-base-mismatch", "pending"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			a := seedEngineerSubmission(t, s, false)
			switch name {
			case "superseded":
				// Preserve the acknowledged original and its assignment; only the latest handoff changes.
				launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at,enqueued_at) SELECT '71990bd6-b087-449a-9be4-540b94275aff',agent_run_id,run_generation,step_kind,'new',input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at,now()+interval '1 second' FROM pm_step_executions`)
			case "failed-handoff":
				launcherExec(t, s, `UPDATE pm_step_executions SET state='failed'`)
			case "run-not-current":
				launcherExec(t, s, `UPDATE agent_runs SET status='reviewing'`)
			case "review-identity-mismatch":
				launcherExec(t, s, `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{engineer_assignment,review_execution_id}','"71990bd6-b087-449a-9be4-540b94275aff"')`)
			case "assignment-base-mismatch":
				launcherExec(t, s, `UPDATE pm_step_executions SET input=jsonb_set(input,'{base_sha}',to_jsonb(repeat('f',40)))`)
			case "pending":
				launcherExec(t, s, `UPDATE pm_step_executions SET effect_state='applying'`)
			}
			before, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			if name == "superseded" {
				require.NotNil(t, before.Get("locked_by"))
				require.NotNil(t, before.Get("lease_until"))
			}
			blocked, err := s.blockEngineerRejection(testRunID(t, s, "o/r", 1), strings.ToUpper(a.Step), "{"+a.Generation+"}", "specific refusal")
			require.NoError(t, err)
			if name == "rejection" {
				require.NotNil(t, blocked)
				require.Equal(t, "blocked", blocked.Get("status"))
				require.Equal(t, "Engineer report rejected: specific refusal", blocked.Get("block_reason"))
				require.Nil(t, blocked.Get("lease_until"))
				require.Nil(t, blocked.Get("locked_by"))
			} else {
				require.Nil(t, blocked)
				after, err := s.reviewRun("o/r", 1)
				require.NoError(t, err)
				require.True(t, pyjson.Equal(before, after))
			}
			blocked, err = s.blockEngineerRejection(testRunID(t, s, "o/r", 1), a.Step, a.Generation, "repeat")
			require.NoError(t, err)
			require.Nil(t, blocked)
		})
	}
}

func TestEngineerAnchor(t *testing.T) {
	s, _ := testStore(t)
	a := seedEngineerSubmission(t, s, false)
	launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"prepared_review_inputs":null}'`)
	anchor := PreparedReviewInput{Generation: a.Generation, HeadSHA: a.Head, InputSHA256: strings.Repeat("c", 64), ProfileOptions: []byte("{}")}
	require.NoError(t, s.LockPMRun(testRunID(t, s, "o/r", 1), func(tx *ReviewTx, run *PMRun) error {
		return tx.AnchorPrepared(run.RunID, a.IDs[3], anchor)
	}))
	launcherExec(t, s, `CREATE FUNCTION reject_submission() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture INSERT failure'; END $$; CREATE TRIGGER reject_submission BEFORE INSERT ON engineer_submissions FOR EACH ROW EXECUTE FUNCTION reject_submission()`)
	_, _, err := s.submitEngineer(a, false)
	require.ErrorContains(t, err, "fixture INSERT failure")
	require.Zero(t, engineerCount(t, s, "engineer_submissions"))
	require.Zero(t, engineerCount(t, s, "review_workflow_selections"))
	run, err := s.ReadPMRun(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.Equal(t, &anchor, run.Metadata.PreparedInputs[a.IDs[3]])
	sentinel := errors.New("rollback anchor")
	require.ErrorIs(t, s.LockPMRun(testRunID(t, s, "o/r", 1), func(tx *ReviewTx, run *PMRun) error {
		require.NoError(t, tx.AnchorPrepared(run.RunID, a.IDs[3], PreparedReviewInput{}))
		return sentinel
	}), sentinel)
	launcherExec(t, s, `DROP TRIGGER reject_submission ON engineer_submissions`)
	_, created, err := s.submitEngineer(a, false)
	require.NoError(t, err)
	require.True(t, created)
}

func TestEngineerJSONBRefusal(t *testing.T) {
	for _, tc := range []struct{ name, value string }{{"nan", `{"x":NaN}`}, {"nul", `{"x":"\u0000"}`}} {
		t.Run("commands-engineer-"+tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			a := seedEngineerSubmission(t, s, false)
			var err error
			a.Evidence, err = pyjson.DecodeWithOptions([]byte(tc.value), pyjson.DecodeOptions{Evidence: true})
			require.NoError(t, err)
			_, _, err = s.submitEngineer(a, false)
			require.Error(t, err)
			require.Zero(t, engineerCount(t, s, "engineer_submissions"))
			run, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.Equal(t, "engineering", run.Get("status"))
		})
	}
}

func TestEngineerRepair(t *testing.T) {
	for _, kind := range []string{"fix-handoff", "repair-not-applied"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := testStore(t)
			seedCommandResult(t, s, "fix_required", "")
			a := seedEngineerSubmission(t, s, true)
			launcherExec(t, s, `UPDATE review_results SET applied_at=CASE WHEN $1 THEN now() ELSE NULL END,next_step='fix'`, kind == "fix-handoff")
			launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,source_review_execution_id,dedupe_key,input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at) SELECT '71990bd6-b087-449a-9be4-540b94275a20',agent_run_id,run_generation,'triage',$1::uuid,'triage',input_sha256,input,state,'{"action":"fix"}',result_sha256,completed_at,effect_state,deadline_at FROM pm_step_executions`, selectionExecution)
			launcherExec(t, s, `UPDATE pm_step_executions SET step_kind='fix_handoff',source_review_execution_id=$1,parent_step_execution_id='71990bd6-b087-449a-9be4-540b94275a20' WHERE step_execution_id=$2`, selectionExecution, a.Step)
			launcherExec(t, s, `UPDATE agent_runs SET status='fixing'`)
			_, created, err := s.submitEngineer(a, false)
			if kind == "repair-not-applied" {
				require.EqualError(t, err, "repair submission is not tied to the accepted current review")
				require.False(t, created)
				require.Zero(t, engineerCount(t, s, "engineer_submissions"))
			} else {
				require.NoError(t, err)
				require.True(t, created)
			}
		})
	}
}

func TestEngineerHistory(t *testing.T) {
	s, _ := testStore(t)
	seedCommandResult(t, s, "fix_required", "")
	latest, err := s.ReviewLatestCompleted(testRunID(t, s, "o/r", 1), "")
	require.NoError(t, err)
	require.Equal(t, selectionExecution, latest.ExecutionID)
	excluded, err := s.ReviewLatestCompleted(testRunID(t, s, "o/r", 1), selectionExecution)
	require.NoError(t, err)
	require.Nil(t, excluded)
	history, err := s.reviewDispositionHistory(testRunID(t, s, "o/r", 1), "")
	require.NoError(t, err)
	require.Len(t, history, 1)
	entry := reviewObject(history[0])
	require.Equal(t, selectionExecution, entry.Get("execution_id"))
	require.Equal(t, "fix_required", entry.Get("status"))
	require.Len(t, entry.Get("dispositions"), 1)
	for _, repo := range []string{"o/r", "other/repo"} {
		history, err = s.reviewDispositionHistory(testRunID(t, s, repo, 1), selectionExecution)
		require.NoError(t, err)
		require.Empty(t, history)
	}
	sticky, err := s.ReviewLineageStandard(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.False(t, sticky)
	a := seedEngineerSubmission(t, s, true)
	reviewObject(a.Input.Get("profile_assessment")).Set("profile", reviewprotocol.Standard)
	_, _, err = s.submitEngineer(a, false)
	require.NoError(t, err)
	sticky, err = s.ReviewLineageStandard(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.True(t, sticky)
	launcherExec(t, s, `UPDATE review_finding_dispositions SET candidate_id='sha256:'||repeat('f',64)`)
	history, err = s.reviewDispositionHistory(testRunID(t, s, "o/r", 1), "")
	require.EqualError(t, err, "persisted manager candidate identity is invalid")
	require.Nil(t, history)
}

func TestEngineerMalformedThenResubmit(t *testing.T) {
	s, _ := testStore(t)
	a := seedEngineerSubmission(t, s, false)
	before, err := s.reviewRun(a.Repo, a.Issue)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		corrupt func(*engineerSubmission)
	}{
		{"step", func(a *engineerSubmission) { a.Step = "bad" }},
		{"generation", func(a *engineerSubmission) { a.Generation = "bad" }},
		{"base", func(a *engineerSubmission) { a.Base = a.Base[:39] }},
		{"head", func(a *engineerSubmission) { a.Head = "bad" }},
		{"kind", func(a *engineerSubmission) { a.Kind = "other" }},
		{"empty-evidence", func(a *engineerSubmission) { a.Evidence = pyjson.O() }},
		{"array-evidence", func(a *engineerSubmission) { a.Evidence = []any{} }},
		{"summary", func(a *engineerSubmission) { a.Kind = "blocked" }},
		{"serializable", func(a *engineerSubmission) { a.Details = pyjson.O("unsupported", make(chan int)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			malformed := a
			tc.corrupt(&malformed)
			row, created, err := s.submitEngineer(malformed, true)
			require.Nil(t, row)
			require.False(t, created)
			require.Error(t, err)
			require.Equal(t, "EngineerReportMalformed", err.(*reviewprotocol.Error).Class)
			after, err := s.reviewRun(a.Repo, a.Issue)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(before, after))
			require.Zero(t, engineerCount(t, s, "engineer_submissions"))
		})
	}
	row, created, err := s.submitEngineer(a, false)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, a.IDs[0], row.Get("submission_id"))
	require.Equal(t, 1, engineerCount(t, s, "review_workflow_selections"))
}

func TestEngineerSemanticRejection(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprint("stale=", stale), func(t *testing.T) {
			s, _ := testStore(t)
			a := seedEngineerSubmission(t, s, false)
			before, err := s.reviewRun(a.Repo, a.Issue)
			require.NoError(t, err)
			reason := "base SHA does not match the Engineer assignment"
			if stale {
				a.Generation = "71990bd6-b087-449a-9be4-540b94275aff"
				reason = "stale engineer generation"
			} else {
				a.Base = strings.Repeat("f", 40)
			}
			_, created, err := s.submitEngineer(a, false)
			require.False(t, created)
			require.EqualError(t, err, reason)
			require.Equal(t, "EngineerReportRejected", err.(*reviewprotocol.Error).Class)
			blocked, err := s.blockEngineerRejection(testRunID(t, s, a.Repo, a.Issue), a.Step, a.Generation, reason)
			require.NoError(t, err)
			after, err := s.reviewRun(a.Repo, a.Issue)
			require.NoError(t, err)
			if stale {
				require.Nil(t, blocked)
				require.True(t, pyjson.Equal(before, after))
			} else {
				require.NotNil(t, blocked)
				require.Equal(t, "blocked", after.Get("status"))
				require.Equal(t, "Engineer report rejected: "+reason, after.Get("block_reason"))
			}
		})
	}
}

func TestEngineerCandidateMissingOutcomeAndReplay(t *testing.T) {
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprintf("replay=%t", replay), func(t *testing.T) {
			s, _ := testStore(t)
			a := seedEngineerSubmission(t, s, false)
			corrected := a.Evidence
			a.Evidence = pyjson.O("commands", []any{"fixture check"})
			if replay {
				_, _, payload, err := a.validate(false)
				require.NoError(t, err)
				run, err := s.reviewRun(a.Repo, a.Issue)
				require.NoError(t, err)
				payload.Set("agent_run_id", run.Get("run_id"))
				payload.Set("pm_step_execution_id", a.Step)
				payload.Set("run_generation", a.Generation)
				hash, err := CommandHash(payload)
				require.NoError(t, err)
				launcherExec(t, s, `INSERT INTO engineer_submissions (submission_id,agent_run_id,pm_step_execution_id,run_generation,base_sha,submitted_head_sha,result_kind,verification_evidence,payload_sha256)
VALUES ($1,$2,$3,$4,$5,$6,'candidate','{"commands":["fixture check"]}',$7)`, a.IDs[0], run.Get("run_id"), a.Step, a.Generation, a.Base, a.Head, hash)
				row, created, err := s.submitEngineer(a, true)
				require.NoError(t, err)
				require.False(t, created)
				require.Equal(t, hash, row.Get("payload_sha256"))
				a.Evidence = corrected
				_, _, err = s.submitEngineer(a, true)
				require.ErrorContains(t, err, "different submission")
				return
			}
			row, created, err := s.submitEngineer(a, true)
			require.ErrorContains(t, err, "requires a concrete outcome for the commands")
			require.ErrorContains(t, err, `"outcomes":["passed"]`)
			require.True(t, reviewprotocol.IsClass(err, reviewprotocol.ClassEngineerReportMalformed))
			require.False(t, created)
			require.Nil(t, row)
			require.Zero(t, engineerCount(t, s, "engineer_submissions"))
			a.Evidence = corrected
			row, created, err = s.submitEngineer(a, false)
			require.NoError(t, err)
			require.True(t, created)
			require.Equal(t, a.IDs[0], row.Get("submission_id"))
		})
	}
}
