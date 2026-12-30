package store

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"math"
	"strings"
	"testing"
	"time"
)

func seedHerdrEffect(t *testing.T, s *Store) *pyjson.Object {
	t.Helper()
	seedPMStep(t, s)
	launcherExec(t, s, `UPDATE pm_step_executions SET state='completed',effect_state='applying',result='{"action":"handoff_engineer"}',result_sha256=repeat('a',64),completed_at=now(),effect_started_at=now(),input='{"base_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}'`)
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	return run
}
func TestPMHerdrPersistence(t *testing.T) {
	for _, name := range []string{"stored", "blocked-after-submit", "nonfinite-evidence", "rollback-created", "replaced", "stale"} {
		t.Run("pm-herdr-"+name, func(t *testing.T) {
			s, _ := testStore(t)
			run := seedHerdrEffect(t, s)
			generation := pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation"))
			id := pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "agent_name", "eng-unit", "terminal_id", "term")
			receipt := pyjson.O("step_id", pmTestID, "state", "created", "start_attempted", false)
			if name == "rollback-created" {
				launcherExec(t, s, `CREATE FUNCTION refuse_identity() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.herdr_agent_name IS NOT NULL THEN RAISE EXCEPTION 'fixture identity write refused'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_identity BEFORE UPDATE ON agent_runs FOR EACH ROW EXECUTE FUNCTION refuse_identity()`)
			}
			if name == "nonfinite-evidence" {
				receipt.Set("precheck", pyjson.O("manifest_version", math.NaN()))
			}
			if name == "stale" {
				reviewObject(run.Get("metadata")).Set("orchestration_generation", "00000000-0000-4000-8000-000000000001")
			}
			policy, err := s.PMRecordTerminal(fixturePMRow[PMRun](t, run), pmTestID, fixturePMRow[herdr.SessionIdentity](t, id), fixtureTerminalReceipt(t, receipt))
			if name == "rollback-created" || name == "nonfinite-evidence" || name == "stale" {
				require.Error(t, err)
				current, e := s.reviewRun("o/r", 1)
				require.NoError(t, e)
				require.Nil(t, current.Get("herdr_session"))
				require.Nil(t, reviewObject(current.Get("metadata")).Get("engineer_delivery"))
				return
			}
			// Literals replace app.model_settings.recorded_policy and PM terminal persistence.
			require.NoError(t, err)
			require.Equal(t, []string{"codex", "gpt-6.1-sol", "medium"}, policy)
			current, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			for _, f := range id.Fields {
				require.Equal(t, f.Value, current.Get("herdr_"+f.Key))
			}
			for i, key := range []string{"engine", "model", "effort"} {
				require.Equal(t, policy[i], current.Get("engineer_"+key))
			}
			require.True(t, pyjson.Equal(receipt, reviewObject(current.Get("metadata")).Get("engineer_delivery")))
			if name == "replaced" {
				id.Set("terminal_id", "replacement")
				_, err = s.PMRecordTerminal(fixturePMRow[PMRun](t, run), pmTestID, fixturePMRow[herdr.SessionIdentity](t, id), fixtureTerminalReceipt(t, receipt))
				require.ErrorContains(t, err, "already bound")
				current, err = s.reviewRun("o/r", 1)
				require.NoError(t, err)
				require.Equal(t, "term", current.Get("herdr_terminal_id"))
				return
			}
			receipt.Set("state", "delivered")
			_, err = s.PMRecordTerminal(fixturePMRow[PMRun](t, run), pmTestID, fixturePMRow[herdr.SessionIdentity](t, nil), fixtureTerminalReceipt(t, receipt))
			require.NoError(t, err)
			blocker := ""
			if name == "blocked-after-submit" {
				blocker = "Inspect dialog"
			}
			applied, err := s.PMFinishEngineer(pmTestID, generation, blocker)
			require.NoError(t, err)
			require.True(t, applied)
			current, err = s.reviewRun("o/r", 1)
			require.NoError(t, err)
			status := "engineering"
			if blocker != "" {
				status = "blocked"
			}
			require.Equal(t, status, current.Get("status"))
			require.Equal(t, "delivered", reviewObject(reviewObject(current.Get("metadata")).Get("engineer_delivery")).Get("state"))
			assignment := reviewObject(reviewObject(current.Get("metadata")).Get("engineer_assignment"))
			require.Equal(t, pmTestID, assignment.Get("step_id"))
			require.Equal(t, strings.Repeat("a", 40), assignment.Get("base_sha"))
			require.Equal(t, "applied", pmTestStep(t, s).Get("effect_state"))
		})
	}
}
func TestPMHerdrDeferredRetry(t *testing.T) {
	s, _ := testStore(t)
	run := seedHerdrEffect(t, s)
	generation := pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation"))
	require.NoError(t, s.PMDefer(pmTestID, "00000000-0000-4000-8000-000000000001"))
	require.Equal(t, "applying", pmTestStep(t, s).Get("effect_state"))
	require.NoError(t, s.PMDefer(pmTestID, generation))
	row := pmTestStep(t, s)
	require.Equal(t, "pending", row.Get("effect_state"))
	require.Equal(t, "engineer_delivery_not_attempted", row.Get("error_code"))
	effects, err := s.pmEffects(testRunID(s, "o/r", 1))
	require.NoError(t, err)
	require.Empty(t, effects)
	launcherExec(t, s, `UPDATE pm_step_executions SET effect_started_at=now()-interval '61 seconds'`)
	effects, err = s.pmEffects(testRunID(s, "o/r", 1))
	require.NoError(t, err)
	require.Len(t, effects, 1)
	row, err = s.pmBeginEffect(pmTestID)
	require.NoError(t, err)
	require.Equal(t, "applying", row.Get("effect_state"))
	require.Equal(t, "engineer_delivery_not_attempted", row.Get("error_code"))
}
func TestPMHerdrEffectProcess(t *testing.T) {
	s, _ := testStore(t)
	seedHerdrEffect(t, s)
	deadline := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
	require.NoError(t, s.PMRecordEffectProcess(pmTestID, 123, 124, deadline))
	row := pmTestStep(t, s)
	require.True(t, pyjson.Equal(123, row.Get("effect_process_pid")))
	require.True(t, pyjson.Equal(124, row.Get("effect_process_group_id")))
	actual, err := ReviewTime(row.Get("effect_deadline_at"))
	require.NoError(t, err)
	require.True(t, deadline.Equal(actual))
	require.NoError(t, s.PMCompleteEffectProcess(pmTestID))
	require.NotNil(t, pmTestStep(t, s).Get("effect_process_completed_at"))
	launcherExec(t, s, `UPDATE pm_step_executions SET effect_state='applied'`)
	require.ErrorContains(t, s.PMRecordEffectProcess(pmTestID, 555, 555, deadline), "ownership changed")
}
func TestPMHerdrBlockReceipt(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "pending-receipt"}[uncertain], func(t *testing.T) {
			s, _ := testStore(t)
			seedHerdrEffect(t, s)
			receipt := pyjson.O("step_id", pmTestID, "state", "not_attempted")
			blocked, err := s.pmBlock(pmTestID, "Inspect identity", "missing_agent", uncertain, receipt)
			require.NoError(t, err)
			require.True(t, blocked)
			current, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.Equal(t, "blocked", current.Get("status"))
			require.Equal(t, "Inspect identity", current.Get("block_reason"))
			require.True(t, pyjson.Equal(receipt, reviewObject(current.Get("metadata")).Get("engineer_delivery")))
			state := "applied"
			if uncertain {
				state = "uncertain"
			}
			require.Equal(t, state, pmTestStep(t, s).Get("effect_state"))
			require.Nil(t, current.Get("lease_until"))
		})
	}
}

// Substitute Herdr responses at its transport boundary; no model CLI is started.
func TestEngineerSessionObservations(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			s, _ := testStore(t)
			run := seedHerdrEffect(t, s)
			launcherExec(t, s, `UPDATE agent_runs SET engineer_engine=$1`, engine)
			identity := herdr.SessionIdentity{Session: "unit-session", WorkspaceID: "ws", PaneID: "pane", AgentName: "eng-unit", TerminalID: "term"}
			rawSession := ""
			prompts := 0
			gateway, err := herdr.New("unit-session", engine, nil, func(args []string, _ time.Duration) (string, string, int, error) {
				agent := `{"name":"eng-unit","workspace_id":"ws","pane_id":"pane","terminal_id":"term","agent":"` + engine + `","agent_status":"%s"` + rawSession + `}`
				switch args[3] {
				case "get":
					return `{"agent":` + fmt.Sprintf(agent, "idle") + `}`, "", 0, nil
				case "explain":
					return `{"state":"idle","manifest_version":1,"matched_rule":{"id":"idle","state":"idle"}}`, "", 0, nil
				case "prompt":
					prompts++
					return `{"agent":` + fmt.Sprintf(agent, "working") + `}`, "", 0, nil
				default:
					t.Fatalf("unexpected Herdr call: %v", args)
					return "", "", 0, nil
				}
			}, nil, t.TempDir())
			require.NoError(t, err)
			gateway.Launchctl = nil // No ambient launchd reads in this transport fixture.
			sessions := func(issue int) []map[string]any {
				raw, err := s.RunEvidence(context.Background(), testRunID(s, "o/r", issue))
				require.NoError(t, err)
				var evidence struct {
					Sessions []map[string]any `json:"engineer_sessions"`
				}
				require.NoError(t, json.Unmarshal(raw, &evidence))
				require.NotNil(t, evidence.Sessions)
				return evidence.Sessions
			}
			require.Empty(t, sessions(1))
			_, err = s.ResolveRun(context.Background(), "", "o/r", 99)
			require.Error(t, err)
			idSession := func(id string) string {
				return `,"agent_session":{"source":"herdr:` + engine + `","agent":"` + engine + `","kind":"id","value":"` + id + `"}`
			}
			previousCount := 0
			for i, tc := range []struct {
				report, want string
				count        int
			}{
				{"", "", 0},
				{`,"agent_session":null`, "", 0},
				{`,"agent_session":"old-string-shape"`, "", 0},
				{`,"agent_session":[]`, "", 0},
				{`,"agent_session":42`, "", 0},
				{`,"agent_session":{}`, "", 0},
				{`,"agent_session":{"source":"herdr:claude","agent":"claude","kind":"path","value":"/sessions/ignored.jsonl"}`, "", 0},
				{`,"agent_session":{"source":"herdr:codex","agent":"codex","kind":"id","value":42}`, "", 0},
				{`,"agent_session":{"source":"herdr:codex","agent":"codex","kind":"id"}`, "", 0},
				{`,"agent_session":{"source":"herdr:codex","kind":"id","value":"missing-agent"}`, "", 0},
				{`,"agent_session":{"source":false,"agent":"codex","kind":"id","value":"bad-source"}`, "", 0},
				{`,"agent_session":{"source":"herdr:codex","agent":"codex","kind":42,"value":"bad-kind"}`, "", 0},
				{idSession(""), "", 0},
				{idSession("01a24099-first"), "01a24099-first", 1},
				{idSession("01a24099-first"), "01a24099-first", 1},
				{"", "", 1},
				{idSession("01a24099-first"), "01a24099-first", 1},
				{idSession("01a24099-second"), "01a24099-second", 2},
				{idSession("01a24099-first"), "01a24099-first", 3},
			} {
				rawSession = tc.report
				// Each handoff uses its own finite step, while the terminal is reused.
				stepID := pmTestID
				if i > 0 {
					stepID, err = UUID()
					require.NoError(t, err)
					launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,result,result_sha256,completed_at,effect_state,effect_started_at,deadline_at)
      SELECT $1::uuid,agent_run_id,run_generation,step_kind,$1::text,input_sha256,input,state,result,result_sha256,completed_at,effect_state,effect_started_at,deadline_at FROM pm_step_executions WHERE step_execution_id=$2`, stepID, pmTestID)
				}
				delivery, err := gateway.DeliverBound(identity, "step")
				require.NoError(t, err, "report %s", tc.report)
				require.Equal(t, tc.want, delivery.SessionID)
				decoded, err := pyjson.Decode(delivery.Payload)
				require.NoError(t, err)
				receipt := decoded.(*pyjson.Object)
				receipt.Set("step_id", stepID)
				receipt.Set("state", "delivered")
				_, err = s.PMRecordTerminal(fixturePMRow[PMRun](t, run), stepID, fixturePMRow[herdr.SessionIdentity](t, nil), fixtureTerminalReceipt(t, receipt))
				require.NoError(t, err)
				rows, err := reviewAll(s.conn, `SELECT payload,recorded_at FROM run_events WHERE kind=$1 ORDER BY recorded_at,event_id`, RunEventEngineerSessionObserved)
				require.NoError(t, err)
				require.Len(t, rows, tc.count)
				listed := sessions(1)
				require.Len(t, listed, tc.count)
				if tc.want != "" {
					latest := reviewObject(rows[len(rows)-1].Get("payload"))
					require.Equal(t, tc.want, latest.Get("session_id"))
					require.Equal(t, engine, latest.Get("engine"))
					if tc.count > previousCount {
						require.Equal(t, stepID, latest.Get("step_execution_id"))
					}
				}
				previousCount = tc.count
				require.Equal(t, i+1, prompts)
				for j, row := range rows {
					payload := reviewObject(row.Get("payload"))
					require.Equal(t, payload.Get("session_id"), listed[j]["session_id"])
					require.Equal(t, payload.Get("engine"), listed[j]["engine"])
					require.Equal(t, payload.Get("step_execution_id"), listed[j]["step_execution_id"])
					require.NotEmpty(t, listed[j]["recorded_at"])
				}
				current, err := s.reviewRun("o/r", 1)
				require.NoError(t, err)
				require.NotEqual(t, "blocked", current.Get("status"))
				require.Nil(t, reviewObject(reviewObject(current.Get("metadata")).Get("engineer_delivery")).Get("session_id"))
			}
		})
	}
}
