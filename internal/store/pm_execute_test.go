package store

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func pmExecuteResult() *pyjson.Object {
	return pyjson.O("action", "handoff_engineer", "summary", "PM contract complete", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", nil)
}

func TestPMRecordProcess(t *testing.T) {
	for _, name := range []string{"record", "pm-execute-owner-changed", "generation-changed", "not-running", "pm-execute-record-process-refused"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			seedPMStep(t, s)
			job, err := s.pmClaim(selectionOwner)
			require.NoError(t, err)
			generation := pyjson.Str(job.Get("run_generation"))
			switch name {
			case "pm-execute-owner-changed":
				launcherExec(t, s, `UPDATE pm_step_executions SET owner_token=gen_random_uuid()`)
			case "generation-changed":
				generation = "00000000-0000-0000-0000-000000000000"
			case "not-running":
				launcherExec(t, s, `UPDATE pm_step_executions SET state='failed'`)
			case "pm-execute-record-process-refused":
				launcherExec(t, s, `CREATE FUNCTION refuse_process() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.process_pid IS NOT NULL AND OLD.process_pid IS NULL THEN RETURN NULL; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_process BEFORE UPDATE ON pm_step_executions FOR EACH ROW EXECUTE FUNCTION refuse_process()`)
			}
			before := pmTestStep(t, s)
			err = s.PMRecordProcess(pmTestID, selectionOwner, generation, 123, 456)
			if name == "record" {
				require.NoError(t, err)
				row := pmTestStep(t, s)
				// Literals replace app.pm_steps.PmStepExecutions.record_process.
				require.True(t, pyjson.Equal(123, row.Get("process_pid")))
				require.True(t, pyjson.Equal(456, row.Get("process_group_id")))
				require.Equal(t, "running", row.Get("state"))
				return
			}
			var execution *reviewprotocol.Error
			require.ErrorAs(t, err, &execution)
			require.Equal(t, "execution_ownership_changed", execution.Code)
			require.True(t, execution.Uncertain)
			require.True(t, pyjson.Equal(before, pmTestStep(t, s)))
			// The process-record trigger refusal leaves ownership intact, so fail can persist uncertainty.
			require.NoError(t, s.PMFail(pmTestID, selectionOwner, generation, "execution_ownership_changed", true))
			row := pmTestStep(t, s)
			if name == "pm-execute-record-process-refused" {
				require.Equal(t, "uncertain", row.Get("state"))
				require.Equal(t, "pending", row.Get("effect_state"))
				require.Equal(t, "execution_ownership_changed", row.Get("error_code"))
				require.NotNil(t, row.Get("completed_at"))
			} else {
				require.True(t, pyjson.Equal(before, row))
			}
		})
	}
}

func TestPMComplete(t *testing.T) {
	for _, name := range []string{"planning", "pm-execute-owner-changed", "generation-changed", "not-running", "pm-execute-nul-result", "pm-execute-no-attention-reason", "pm-execute-python-whitespace"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			seedPMStep(t, s)
			job, err := s.pmClaim(selectionOwner)
			require.NoError(t, err)
			generation := pyjson.Str(job.Get("run_generation"))
			value := pmExecuteResult()
			switch name {
			case "pm-execute-owner-changed":
				launcherExec(t, s, `UPDATE pm_step_executions SET owner_token=gen_random_uuid()`)
			case "generation-changed":
				generation = "00000000-0000-0000-0000-000000000000"
			case "not-running":
				launcherExec(t, s, `UPDATE pm_step_executions SET state='failed'`)
			case "pm-execute-nul-result":
				value.Set("summary", "\x00")
			case "pm-execute-no-attention-reason":
				value.Set("action", "human_attention")
			case "pm-execute-python-whitespace":
				value.Set("summary", "\x1c")
			}
			before := pmTestStep(t, s)
			row, err := s.pmComplete(pmTestID, selectionOwner, generation, value)
			switch name {
			case "planning":
				require.NoError(t, err)
				require.NotNil(t, row)
				// Literals replace app.pm_steps.PmStepExecutions.complete and sha256.
				require.Equal(t, "completed", row.Get("state"))
				require.Equal(t, "pending", row.Get("effect_state"))
				require.True(t, pyjson.Equal(value, row.Get("result")))
				require.Equal(t, "16b2054df5983220bfc0d22dd3f3d896215b4313118634449bd4540a48d17f09", row.Get("result_sha256"))
				require.NotNil(t, row.Get("completed_at"))
				require.Nil(t, row.Get("error_code"))
				require.True(t, pyjson.Equal(row, pmTestStep(t, s)))
			case "pm-execute-nul-result", "pm-execute-no-attention-reason", "pm-execute-python-whitespace":
				require.Error(t, err)
				require.Nil(t, row)
				code := "invalid_final_result"
				if name == "pm-execute-nul-result" {
					var postgres *pgconn.PgError
					require.ErrorAs(t, err, &postgres)
					require.Equal(t, "22P05", postgres.Code)
					code = "UntranslatableCharacter"
				} else {
					var invalid *reviewprotocol.Error
					require.ErrorAs(t, err, &invalid)
					require.Equal(t, "ValueError", invalid.Class)
				}
				require.True(t, pyjson.Equal(before, pmTestStep(t, s)))
				// Go's accepted autocommit residual: failure remains writable after the JSONB error.
				require.NoError(t, s.PMFail(pmTestID, selectionOwner, generation, code, false))
				row = pmTestStep(t, s)
				require.Equal(t, "failed", row.Get("state"))
				require.Equal(t, "pending", row.Get("effect_state"))
				require.Equal(t, code, row.Get("error_code"))
				require.NotNil(t, row.Get("completed_at"))
				require.Nil(t, row.Get("result"))
				require.Nil(t, row.Get("result_sha256"))
			default:
				require.NoError(t, err)
				require.Nil(t, row)
				require.NoError(t, s.PMFail(pmTestID, selectionOwner, generation, "execution_ownership_changed", true))
				require.True(t, pyjson.Equal(before, pmTestStep(t, s)))
			}
		})
	}
}

func TestPMExecuteFailureCodes(t *testing.T) {
	// Literals replace app.pm_steps.PmStepExecutions.fail for the moved stream partitions.
	for _, code := range []string{"deadline_exceeded", "malformed_stream", "nonzero_exit", "provider_failure", "missing_or_duplicate_terminal", "truncated_stream", "event_limit_exceeded", "output_limit_exceeded", "descendants_remaining", "invalid_final_result"} {
		t.Run(code, func(t *testing.T) {
			s, _ := testStore(t)
			seedPMStep(t, s)
			job, err := s.pmClaim(selectionOwner)
			require.NoError(t, err)
			generation := pyjson.Str(job.Get("run_generation"))
			require.NoError(t, s.PMRecordProcess(pmTestID, selectionOwner, generation, 123, 123))
			require.NoError(t, s.PMFail(pmTestID, selectionOwner, generation, code, false))
			row := pmTestStep(t, s)
			require.Equal(t, "failed", row.Get("state"))
			require.Equal(t, "pending", row.Get("effect_state"))
			require.Equal(t, code, row.Get("error_code"))
			require.NotNil(t, row.Get("completed_at"))
			require.True(t, pyjson.Equal(123, row.Get("process_pid")))
			require.True(t, pyjson.Equal(123, row.Get("process_group_id")))
			require.Nil(t, row.Get("result"))
			require.Nil(t, row.Get("result_sha256"))
			failures, err := s.pmFailures(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Len(t, failures, 1)
			require.Equal(t, pmTestID, failures[0].Get("step_execution_id"))
			require.Equal(t, code, failures[0].Get("error_code"))
			// A replay cannot replace the already terminal result/error.
			require.NoError(t, s.PMFail(pmTestID, selectionOwner, generation, "other", true))
			require.True(t, pyjson.Equal(row, pmTestStep(t, s)))
		})
	}
}
