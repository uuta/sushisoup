package prwatcher

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func boundPromptRun() *pyjson.Object {
	run, _, _, _ := promptFixture()
	for k, v := range map[string]string{"session": "engineers", "workspace_id": "ws", "pane_id": "pane", "terminal_id": "term", "agent_name": "engineer-12"} {
		run.Set("herdr_"+k, v)
	}
	return run
}
func handoffCheckout(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	tips := filepath.Join(dir, "app", "provider_tips")
	require.NoError(t, os.MkdirAll(tips, 0700))
	for _, engine := range []string{"codex", "claude"} {
		require.NoError(t, os.WriteFile(filepath.Join(tips, engine+".txt"), []byte("  tips for "+engine+"\n"), 0600))
	}
	return dir
}
func handoffCallbacks(h *LiveHandoffs) map[string]func(*store.WatcherRun, PRReality, []string) (herdr.Delivery, error) {
	return map[string]func(*store.WatcherRun, PRReality, []string) (herdr.Delivery, error){"review_validation": h.ReviewValidation, "review_fix": h.ReviewFix, "ci_classification": h.CIClassification, "ci_fix": h.CIFix, "conflict": func(run *store.WatcherRun, r PRReality, _ []string) (herdr.Delivery, error) {
		return h.Conflict(run, r)
	}}
}

// test_herdr_gateway.py:471,484,610,622: all five callbacks use the
// stored identity and recorded engine (including historical NULL), append
// provider tips, and never append the Claude headless tool limit.
func TestHandoffsStoredEngineer(t *testing.T) {
	checkout := handoffCheckout(t)
	for _, engine := range []any{"codex", "claude", nil} {
		expected := "codex"
		if engine != nil {
			expected = engine.(string)
		}
		h := &LiveHandoffs{TipsCheckout: checkout, Prompts: testPrompts(), Repositories: map[string]config.Repository{"o/r": {WorkspaceRoot: "/snapshot/root/", DefaultBranch: "main"}}}
		for kind, callback := range handoffCallbacks(h) {
			t.Run(kind+"/"+pyjson.Str(engine), func(t *testing.T) {
				run := boundPromptRun()
				run.Set("engineer_engine", engine)
				run.Set("engineer_model", "recorded-model")
				run.Set("engineer_effort", "high")
				_, r, keys, ciKeys := promptFixture()
				if kind == "ci_classification" || kind == "ci_fix" {
					keys = ciKeys
				}
				var want string
				var e error
				switch kind {
				case "review_validation":
					want, e = h.Prompts.BuildValidation(fixtureAs[store.WatcherRun](run), r, keys)
				case "review_fix":
					want, e = h.Prompts.BuildFix(fixtureAs[store.WatcherRun](run), r, keys)
				case "ci_classification":
					want, e = h.Prompts.BuildCIClassification(fixtureAs[store.WatcherRun](run), r, keys)
				case "ci_fix":
					want, e = h.Prompts.BuildCIFix(fixtureAs[store.WatcherRun](run), r, keys)
				case "conflict":
					run.Set("parent_branch", "release")
					r.BaseBranch = "release"
					want, e = h.Prompts.BuildConflict(fixtureAs[store.WatcherRun](run), r, "/snapshot/root/.worktrees/12", "main")
					for _, operation := range []string{"diagnose", "integrate", "push"} {
						require.Contains(t, want, "base-sync "+operation+" --worktree /snapshot/root/.worktrees/12 --base release --branch feat/12 --default-branch main")
					}
				}
				require.NoError(t, e)
				gateway := NewMockHerdr(t)
				identity, e := fixtureAs[store.WatcherRun](run).Binding.Identity()
				require.NoError(t, e)
				receipt := pyjson.O("state", "delivered", "provenance", "manifest", "identity", fixtureJSON(identity))
				gateway.EXPECT().DeliverBound(identity, want+"\n\n  tips for "+expected+"\n").Return(fixtureDelivery(receipt), nil).Once()
				h.NewHerdr = func(session, provider string) (Herdr, error) {
					require.Equal(t, "engineers", session)
					require.Equal(t, expected, provider)
					return gateway, nil
				}
				got, e := callback(fixtureAs[store.WatcherRun](run), r, keys)
				require.NoError(t, e)
				requireFixture(t, receipt, got)
			})
		}
	}
}

// TestLiveValidationHandoff and test_pr_handoff_safety.py:318: do not swallow
// either proven non-delivery or uncertain delivery, or replace its evidence.
func TestHandoffsDeliveryErrors(t *testing.T) {
	h := &LiveHandoffs{TipsCheckout: handoffCheckout(t), Prompts: testPrompts()}
	for kind, callback := range handoffCallbacks(h) {
		for _, class := range []string{"DeliveryNotAttempted", "DeliveryUncertain"} {
			t.Run(kind+"/"+class, func(t *testing.T) {
				gateway := NewMockHerdr(t)
				h.NewHerdr = func(string, string) (Herdr, error) { return gateway, nil }
				run := boundPromptRun()
				_, r, _, _ := promptFixture()
				identity, e := fixtureAs[store.WatcherRun](run).Binding.Identity()
				require.NoError(t, e)
				sentinel := herdr.Failure(reviewprotocol.Class(class), "ack lost", pyjson.O("attempt", "original"))
				gateway.EXPECT().DeliverBound(identity, mock.Anything).Return(fixtureDelivery(nil), sentinel).Once()
				got, e := callback(fixtureAs[store.WatcherRun](run), r, nil)
				require.Empty(t, got.Payload)
				require.Same(t, sentinel, e)
			})
		}
	}
}

// Evaluation order: builder -> identity -> factory -> provider tips -> Deliver.
// Failures stay inside the public callback for Part 10's uncertain receipt.
func TestHandoffsEvaluationOrder(t *testing.T) {
	for kind := range handoffCallbacks(&LiveHandoffs{}) {
		t.Run(kind, func(t *testing.T) {
			h := &LiveHandoffs{TipsCheckout: t.TempDir(), Prompts: testPrompts(), NewHerdr: func(string, string) (Herdr, error) { t.Fatal("factory must not run"); return nil, nil }}
			callback := handoffCallbacks(h)[kind]
			run, _, _, _ := promptFixture()
			sentinel := errors.New("home unavailable")
			h.Prompts.Home = func() (string, error) { return "", sentinel }
			_, e := callback(fixtureAs[store.WatcherRun](run), PRReality{}, nil)
			require.Same(t, sentinel, e)
			h.Prompts = testPrompts()
			_, e = callback(fixtureAs[store.WatcherRun](run), PRReality{}, nil)
			var he *herdr.Error
			require.ErrorAs(t, e, &he)
			require.Equal(t, "LegacyIdentity", he.Class)
			run = boundPromptRun()
			factoryErr := errors.New("factory failed")
			h.NewHerdr = func(session, engine string) (Herdr, error) { return nil, factoryErr }
			_, e = callback(fixtureAs[store.WatcherRun](run), PRReality{}, nil)
			require.Same(t, factoryErr, e)
			gateway := NewMockHerdr(t)
			h.NewHerdr = func(string, string) (Herdr, error) { return gateway, nil }
			_, e = callback(fixtureAs[store.WatcherRun](run), PRReality{}, nil)
			require.Error(t, e)
			gateway.AssertNotCalled(t, "Deliver")
		})
	}
	h := &LiveHandoffs{Prompts: testPrompts(), NewHerdr: func(string, string) (Herdr, error) { t.Fatal("bad key must fail while building"); return nil, nil }}
	for _, callback := range []func(*store.WatcherRun, PRReality, []string) (herdr.Delivery, error){h.CIClassification, h.CIFix} {
		_, e := callback(fixtureAs[store.WatcherRun](pyjson.O()), PRReality{}, []string{"absent"})
		var pe *reviewprotocol.Error
		require.ErrorAs(t, e, &pe)
		require.Equal(t, "KeyError", pe.Class)
	}
}
