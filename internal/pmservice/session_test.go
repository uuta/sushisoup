package pmservice

import (
	"errors"
	"github.com/uuta/sushisoup/internal/herdr"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestSelectionObservesEngineerSession(t *testing.T) {
	for _, outcome := range []string{"observed", "empty", "read-failed", "factory-failed", "applied", "uncertain", "claim-refused"} {
		t.Run(outcome, func(t *testing.T) {
			db := NewMockStore(t)
			gateway := NewMockHerdr(t)
			run := passRun()
			identity := pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "agent_name", "eng-unit", "terminal_id", "term")
			for _, f := range identity.Fields {
				run.Set("herdr_"+f.Key, f.Value)
			}
			run.Set("engineer_engine", "codex")
			job := passJob("review_selection", "pending")
			job.Set("result", pyjson.O("action", "select_review"))
			skip := outcome == "applied" || outcome == "uncertain" || outcome == "claim-refused"
			if outcome == "applied" || outcome == "uncertain" {
				job.Set("effect_state", outcome)
			} else if outcome == "claim-refused" {
				db.EXPECT().PMBeginEffect(passID).Return(nil, nil).Once()
			} else {
				db.EXPECT().PMBeginEffect(passID).Return(fixtureRow[store.PMStep](t, job), nil).Once()
			}
			factories := 0
			w := worker{db: db, serviceCwd: "/service", d: Dependencies{NewHerdr: func(session, engine, cwd string) (Herdr, error) {
				factories++
				require.Equal(t, "unit-session", session)
				require.Equal(t, "codex", engine)
				require.Equal(t, "/service", cwd)
				if outcome == "factory-failed" {
					return nil, errors.New("offline")
				}
				return gateway, nil
			}}}
			if !skip {
				if outcome != "factory-failed" {
					session := ""
					var err error
					if outcome == "observed" {
						session = "session-A"
					}
					if outcome == "read-failed" {
						err = errors.New("offline")
					}
					gateway.EXPECT().ObserveBoundSession(*fixtureRow[herdr.SessionIdentity](t, identity)).Return(session, err).Once()
				}
				db.EXPECT().PMFinishSelection(fixtureRunID(1), fixtureRow[store.PMStep](t, job), mock.MatchedBy(func(o *store.EngineerSessionObservation) bool {
					if outcome != "observed" {
						return o == nil
					}
					return o != nil && o.SessionID == "session-A" && o.Engine == "codex" && o.Identity == *fixtureRow[herdr.SessionIdentity](t, identity)
				})).Return(nil).Once()
			}
			applied, err := w.apply(config.Repository{}, fixtureRow[store.PMRun](t, run), fixtureRow[store.PMStep](t, job))
			require.NoError(t, err)
			require.Equal(t, !skip, applied)
			if skip {
				require.Zero(t, factories)
			} else {
				require.Equal(t, 1, factories)
			}
		})
	}
}
