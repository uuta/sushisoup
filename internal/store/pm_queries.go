package store

import "github.com/uuta/sushisoup/internal/reviewprotocol"

const engineerDeliveryNotAttempted = "engineer_delivery_not_attempted"

// SQL copied from the Python service at da2b183; clause and lock order are intentional.

// app/pm_steps.py:741
const reviewRewriteAuthorized = `EXISTS (SELECT 1 FROM run_events a WHERE a.agent_run_id=r.run_id
    AND a.generation::text=r.metadata->>'orchestration_generation' AND a.kind='local_review_rewrite_authorized'
    AND a.payload->>'review_execution_id'=e.execution_id::text)`

const pmEnqueueReviewTriageLocked1SQL = `SELECT e.*,rr.status AS result_status,rr.next_step,rr.applied_at,
    ` + residualReview + ` AS residual, ` + reviewRewriteAuthorized + ` AS rewrite_authorized
    FROM review_executions e JOIN review_results rr USING (execution_id)
    JOIN agent_runs r ON r.run_id=e.agent_run_id WHERE e.execution_id=$1 AND e.agent_run_id=$2`

// app/pm_steps.py:846; arguments: runner, machine, owner
const pmClaim1SQL = `WITH candidate AS (
                   SELECT s.step_execution_id
                   FROM pm_step_executions s
                   JOIN agent_runs r ON r.run_id=s.agent_run_id
                   WHERE s.state='queued' AND s.deadline_at > now()
                     AND r.metadata->>'orchestration_mode'='finite_steps'
                     AND s.run_generation::text=r.metadata->>'orchestration_generation'
                     AND r.runner_id=$1 AND r.machine_id=$2
                     AND r.status NOT IN ('done','cancelled')
                   ORDER BY s.enqueued_at FOR UPDATE SKIP LOCKED LIMIT 1
               ), claimed AS (UPDATE pm_step_executions s
                 SET state='running',owner_token=$3,started_at=now()
               FROM candidate WHERE s.step_execution_id=candidate.step_execution_id
               RETURNING s.*)
               SELECT row_to_json(q) FROM (SELECT s.*, CASE WHEN r.status='reviewing' THEN ` + currentPRRequest + ` END AS review_request_sha256,
                 prior.result->>'rejection_reason' AS retry_reason,
                 prior.result->>'review_request_sha256' AS retry_request_sha256
               FROM claimed s JOIN agent_runs r ON r.run_id=s.agent_run_id
               LEFT JOIN LATERAL (` + prFormatOrigin + `
                 OR s.dedupe_key IN ('resume:'||prior.step_execution_id::text,
                                     'resume:'||prior.step_execution_id::text||':retry'))
                 ORDER BY prior.effect_applied_at DESC LIMIT 1
               ) prior ON true) q`

// app/pm_steps.py:867; arguments: pid, pgid, id, owner, generation
const pmRecordProcess1SQL = `UPDATE pm_step_executions SET process_pid=$1,
                   process_group_id=$2
               WHERE step_execution_id=$3 AND state='running'
                 AND owner_token=$4
                 AND run_generation=$5 RETURNING *`

// app/pm_steps.py:888; arguments: result, sha, id, owner, generation
const pmComplete1SQL = `UPDATE pm_step_executions SET state='completed',result=$1::jsonb,
                   result_sha256=$2,completed_at=now()
               WHERE step_execution_id=$3 AND state='running'
                 AND owner_token=$4
                 AND run_generation=$5 RETURNING *`

// app/pm_steps.py:901; arguments: state, code, id, owner, generation, failure details
const pmFail1SQL = `UPDATE pm_step_executions SET state=$1,error_code=$2,result=$6::jsonb,
                   completed_at=now()
               WHERE step_execution_id=$3 AND state='running'
                 AND owner_token=$4
                 AND run_generation=$5 RETURNING *`

// app/pm_steps.py:914; arguments: runner, machine
const pmRecoverInterrupted1SQL = `UPDATE pm_step_executions s SET state='uncertain',
                   error_code='service_restarted_with_unconfirmed_writer',
                   completed_at=now()
               FROM agent_runs r WHERE r.run_id=s.agent_run_id
                 AND r.runner_id=$1 AND r.machine_id=$2
                 AND s.state='running' RETURNING s.*`

// app/pm_steps.py:926; arguments: repo, issue
const pmListEffects1SQL = `SELECT s.* FROM pm_step_executions s
               JOIN agent_runs r ON r.run_id=s.agent_run_id
               WHERE r.repository_full_name=$1
                 AND r.github_issue_number=$2
                 AND s.run_generation::text=r.metadata->>'orchestration_generation'
                 AND s.state='completed' AND s.effect_state IN ('pending','applying')
                 AND (s.error_code IS DISTINCT FROM '` + engineerDeliveryNotAttempted + `'
                      OR s.effect_started_at <= now() - interval '60 seconds')
               ORDER BY s.enqueued_at`

// app/pm_steps.py:940; arguments: repo, issue
const pmListUnhandledFailures1SQL = `SELECT s.* FROM pm_step_executions s
               JOIN agent_runs r ON r.run_id=s.agent_run_id
               WHERE r.repository_full_name=$1
                 AND r.github_issue_number=$2
                 AND s.run_generation::text=r.metadata->>'orchestration_generation'
                 AND s.state IN ('failed','uncertain')
                 AND s.effect_state='pending' ORDER BY s.enqueued_at`

// app/pm_steps.py:960; arguments: runner, machine
const pmExpireQueued1SQL = `UPDATE pm_step_executions s SET state='failed',
                   error_code='` + string(reviewprotocol.CodeQueueDeadlineExceeded) + `',completed_at=now()
               FROM agent_runs r WHERE r.run_id=s.agent_run_id
                 AND r.runner_id=$1 AND r.machine_id=$2
                 AND s.run_generation::text=r.metadata->>'orchestration_generation'
                 AND s.state='queued' AND s.deadline_at <= now()
               RETURNING s.*`

// app/pm_steps.py:976
const pmBeginEffect1SQL = `SELECT s.*,r.status AS run_status,r.runner_id,r.machine_id,
                              r.metadata AS run_metadata
                       FROM pm_step_executions s JOIN agent_runs r
                         ON r.run_id=s.agent_run_id
                       WHERE s.step_execution_id=$1 FOR UPDATE OF r,s`

// app/pm_steps.py:1006
const pmBeginEffect2SQL = `UPDATE pm_step_executions SET effect_state='applying',
                           effect_started_at=now() WHERE step_execution_id=$1
                           AND effect_state='pending' RETURNING *`

// app/pm_steps.py:1020
const pmRecordEngineerTerminal1SQL = `SELECT s.step_execution_id, EXISTS (SELECT 1 FROM run_events w WHERE w.agent_run_id=s.agent_run_id
  AND w.generation=s.run_generation AND w.kind='local_review_rewrite' AND w.payload->>'step_id'=s.step_execution_id::text) AS rewrite
  FROM pm_step_executions s WHERE s.step_execution_id=$1 AND s.agent_run_id=$2 AND s.run_generation=$3 AND s.effect_state='applying' FOR UPDATE`

// app/pm_steps.py:1045
const pmRecordEngineerTerminal2SQL = `UPDATE agent_runs SET metadata=metadata || jsonb_build_object('engineer_delivery',$1::jsonb) WHERE run_id=$2`

// app/pm_steps.py:1058
const pmFinishEngineerEffect1SQL = `SELECT r.run_id,r.status,s.step_kind FROM agent_runs r JOIN pm_step_executions s ON s.agent_run_id=r.run_id WHERE s.step_execution_id=$1 AND s.run_generation=$2::uuid AND r.metadata->>'orchestration_generation'=$3 AND r.runner_id=$4 AND r.machine_id=$5 FOR UPDATE OF r`

// app/pm_steps.py:1074
const pmFinishEngineerEffect2SQL = `UPDATE pm_step_executions s SET effect_state='applied',
                           effect_applied_at=now(),error_code=NULL FROM agent_runs r
                       WHERE s.step_execution_id=$1 AND s.agent_run_id=r.run_id
                         AND s.effect_state='applying'
                         AND s.run_generation::text=r.metadata->>'orchestration_generation'
                       RETURNING s.step_execution_id,s.step_kind,r.run_id,s.input`

// app/pm_steps.py:1086
var pmFinishEngineerEffect3SQL = "UPDATE agent_runs SET " + transitionAssignment("agent_runs.status", "'engineering'") + `,block_reason=NULL
                           WHERE run_id=$1 AND status='claimed'`

// app/pm_steps.py:1094
const pmFinishEngineerEffect4SQL = `UPDATE agent_runs SET metadata=metadata || jsonb_build_object('engineer_assignment',jsonb_build_object('step_id',$1::text,'generation',metadata->>'orchestration_generation','review_execution_id',metadata->>'review_execution_id') || CASE WHEN $2::text IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('base_sha',$3::text) END) WHERE run_id=$4`

// app/pm_steps.py:1108
var pmFinishEngineerEffect5SQL = "UPDATE agent_runs SET " + transitionAssignment("agent_runs.status", "'blocked'") + `,block_reason=$1,
                               locked_by=NULL,lease_until=NULL WHERE run_id=$2
                               AND status IN ('claimed','engineering','reviewing','fixing','blocked')`

// app/pm_steps.py:1126
const pmFinishReviewSelectionEffect1SQL = `SELECT * FROM pm_step_executions WHERE step_execution_id=$1 FOR UPDATE`

// app/pm_steps.py:1131
const pmFinishReviewSelectionEffect2SQL = `SELECT * FROM review_workflow_selections WHERE pm_step_execution_id=$1 FOR UPDATE`

// app/pm_steps.py:1169
const pmFinishReviewSelectionEffect3SQL = `UPDATE review_workflow_selections SET
                       workflow_identifier=COALESCE(workflow_identifier,$1),
                       workflow_version=COALESCE(workflow_version,$2),
                       workflow_configuration=COALESCE(workflow_configuration,$3::jsonb),
                       selected_at=COALESCE(selected_at,now())
                   WHERE selection_id=$4 RETURNING *`

// app/pm_steps.py:1182
const pmFinishReviewSelectionEffect4SQL = `UPDATE pm_step_executions SET effect_state='applied',effect_applied_at=now()
                   WHERE step_execution_id=$1 AND effect_state='applying'`

// app/pm_steps.py:1195
const pmFinishReviewSelectionEffect5SQL = `UPDATE review_workflow_selections SET dispatched_at=COALESCE(dispatched_at,now())
                   WHERE selection_id=$1`

// app/pm_steps.py:1208; arguments: id, generation, runner, machine
const pmDeferEngineerEffect1SQL = `UPDATE pm_step_executions s
               SET effect_state='pending',effect_started_at=now(),
                   error_code='` + engineerDeliveryNotAttempted + `'
               FROM agent_runs r WHERE s.step_execution_id=$1
                 AND s.agent_run_id=r.run_id AND s.run_generation=$2
                 AND s.run_generation::text=r.metadata->>'orchestration_generation'
                 AND r.runner_id=$3 AND r.machine_id=$4
                 AND s.step_kind IN ('planning','fix_handoff')
                 AND s.state='completed' AND s.effect_state='applying'
                 AND s.effect_process_pid IS NULL RETURNING s.*`

// app/pm_steps.py:1227
const pmFinishTriageEffect1SQL = `SELECT * FROM pm_step_executions WHERE step_execution_id=$1 FOR UPDATE`

// app/pm_steps.py:1244
const pmFinishTriageEffect2SQL = `SELECT rr.status,rr.blocker_kind,rr.next_step,rr.applied_at,
    ` + residualReview + ` AS residual, ` + reviewRewriteAuthorized + ` AS rewrite_authorized
    FROM review_executions e JOIN review_results rr USING (execution_id)
    JOIN agent_runs r ON r.run_id=e.agent_run_id WHERE e.execution_id=$1 AND e.agent_run_id=$2`

// app/pm_steps.py:1264
const pmFinishTriageEffect3SQL = `UPDATE pm_step_executions SET effect_state='applied',
                       effect_applied_at=now() WHERE step_execution_id=$1
                       AND effect_state='applying'`

// app/pm_steps.py:1275
const pmFinishHumanEffect1SQL = `UPDATE pm_step_executions s SET effect_state='applied',
                           effect_applied_at=now() FROM agent_runs r
                       WHERE s.step_execution_id=$1 AND s.agent_run_id=r.run_id
                         AND s.effect_state='applying'
                         AND s.run_generation::text=r.metadata->>'orchestration_generation'
                       RETURNING r.run_id`

// app/pm_steps.py:1286
var pmFinishHumanEffect2SQL = "UPDATE agent_runs SET " + transitionAssignment("agent_runs.status", "'blocked'") + `,block_reason=$1,
                           block_source='human_attention',
                           locked_by=NULL,lease_until=NULL WHERE run_id=$2
                           AND status IN ('claimed','engineering','reviewing','fixing','blocked')`

// app/pm_steps.py:1299
const pmFinishPrEffect1SQL = `UPDATE pm_step_executions s SET effect_state='applied',
                           effect_applied_at=now() FROM agent_runs r,
                           review_executions e,review_results rr,
                           pm_step_executions parent
                       WHERE s.step_execution_id=$1 AND s.step_kind='pr_preparation'
                         AND s.effect_state='applying' AND s.agent_run_id=r.run_id
                         AND (s.effect_process_pid IS NULL OR s.effect_process_completed_at IS NOT NULL)
                         AND s.parent_step_execution_id=parent.step_execution_id
                         AND parent.agent_run_id=r.run_id AND parent.step_kind='triage'
                         AND parent.effect_state='applied'
                         AND parent.result->>'action'='prepare_pr'
                         AND parent.source_review_execution_id=s.source_review_execution_id
                         AND s.source_review_execution_id=e.execution_id
                         AND rr.execution_id=e.execution_id AND e.agent_run_id=r.run_id
                         AND e.state='completed' AND e.head_sha=s.input->>'head_sha'
                         AND s.run_generation::text=r.metadata->>'orchestration_generation'
                         AND r.status='reviewing' AND r.pr_number IS NULL
                         AND r.metadata->>'review_execution_id'=e.execution_id::text
                         AND (rr.status='clean' OR (` + residualReview + ` AND ` + residualIssuesFiled + ` AND ` + residualPRVerified + `)) AND rr.next_step='open_pr'
                         AND rr.applied_at IS NOT NULL
                       RETURNING r.run_id,e.execution_id`

// app/pm_steps.py:1323
var pmFinishPrEffect2SQL = "UPDATE agent_runs SET " + transitionAssignment("agent_runs.status", "'pr_open'") + `,pr_number=$1,
                           block_reason=NULL,metadata=metadata || jsonb_build_object(
                               'review_execution_consumed',$2::text,
                               'pr_open',jsonb_build_object('pr_number',$3::int))
                       WHERE run_id=$4 AND status='reviewing' AND pr_number IS NULL`

// app/pm_steps.py:1345; arguments: pid, pgid, deadline, id
const pmRecordEffectProcess1SQL = `UPDATE pm_step_executions SET effect_process_pid=$1,
                   effect_process_group_id=$2,effect_deadline_at=$3
               WHERE step_execution_id=$4 AND effect_state='applying' RETURNING *`

// app/pm_steps.py:1357; arguments: id
const pmCompleteEffectProcess1SQL = `UPDATE pm_step_executions SET effect_process_completed_at=now()
               WHERE step_execution_id=$1 AND effect_state='applying' RETURNING *`

// app/pm_steps.py:1372
const pmBlockEffectIfCurrent1SQL = `SELECT s.*,r.metadata AS run_metadata,r.run_id,
                              r.runner_id,r.machine_id,r.status AS run_status
                       FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id
                       WHERE s.step_execution_id=$1 FOR UPDATE OF s,r`

// app/pm_steps.py:1393
const pmBlockEffectIfCurrent2SQL = `UPDATE pm_step_executions SET effect_state=$1,error_code=$2,
                           effect_applied_at=CASE WHEN $3='applied' THEN now() ELSE effect_applied_at END
                       WHERE step_execution_id=$4 AND effect_state IN ('pending','applying')`

// app/pm_steps.py:1401
var pmBlockEffectIfCurrent3SQL = "UPDATE agent_runs SET " + transitionAssignment("agent_runs.status", "'blocked'") + `,block_reason=$1,
                           metadata=metadata || $2::jsonb,
                           locked_by=NULL,lease_until=NULL WHERE run_id=$3
                           AND status IN ('claimed','engineering','reviewing','fixing','blocked')
                           AND metadata->>'orchestration_generation'=$4`

// app/review_executions.py:456
const pmEnqueueLocked1SQL = `SELECT * FROM review_executions WHERE execution_id=$1`

// app/review_executions.py:468
const pmEnqueueLocked2SQL = `SELECT * FROM review_workflow_selections
                   WHERE review_execution_id=$1 AND candidate_submission_id=$2
                     AND agent_run_id=$3 AND selected_at IS NOT NULL`

// app/review_executions.py:482
const pmEnqueueLocked3SQL = `SELECT 1 FROM review_executions WHERE agent_run_id=$1
                       AND state IN ('queued','running','publishing','uncertain') LIMIT 1`

// app/review_executions.py:489
const pmEnqueueLocked4SQL = `INSERT INTO review_executions
            (execution_id,agent_run_id,generation,head_sha,request_sha256,state,
             artifact_relative_path,deadline_at,candidate_submission_id)
            VALUES ($1,$2,$3,$4,$5,'queued',$6,$7,$8) RETURNING *`

// app/review_executions.py:498
var pmEnqueueLocked5SQL = "UPDATE agent_runs SET " + transitionAssignment("agent_runs.status", "'reviewing'") + `, block_reason=NULL,
            metadata=(metadata - 'review_execution_consumed') || $1::jsonb WHERE run_id=$2`
