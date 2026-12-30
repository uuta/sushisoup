package prwatcher

import (
	"os"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/prwatcher/cleanup"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

// Handoffs is the reconcile callback boundary. Building stays inside each
// callback so the receipt owner can classify a builder error as uncertain.
type Handoffs interface {
	ReviewValidation(*store.WatcherRun, PRReality, []string) (herdr.Delivery, error)
	ReviewFix(*store.WatcherRun, PRReality, []string) (herdr.Delivery, error)
	CIClassification(*store.WatcherRun, PRReality, []string) (herdr.Delivery, error)
	CIFix(*store.WatcherRun, PRReality, []string) (herdr.Delivery, error)
	Conflict(*store.WatcherRun, PRReality) (herdr.Delivery, error)
}

// Herdr operates on the already stored Engineer identity.
type Herdr interface {
	DeliverBound(herdr.SessionIdentity, string) (herdr.Delivery, error)
}

type LiveHandoffs struct {
	TipsCheckout string
	ServiceCwd   string
	Repositories map[string]config.Repository
	Prompts      PromptBuilder
	NewHerdr     func(session, engine string) (Herdr, error)
}

var _ Handoffs = (*LiveHandoffs)(nil)

// sendEngineerPrompt preserves _send_engineer_prompt's evaluation order. It
// never opens, starts, adopts, or recovers a terminal.
func (h *LiveHandoffs) sendEngineerPrompt(run *store.WatcherRun, prompt string) (herdr.Delivery, error) {
	identity, e := run.Binding.Identity()
	if e != nil {
		return herdr.Delivery{}, e
	}
	policy := run.EngineerPolicy()
	factory := h.NewHerdr
	if factory == nil {
		factory = func(session, engine string) (Herdr, error) {
			return liveHerdr(session, engine, h.ServiceCwd)
		}
	}
	gateway, e := factory(identity.Session, policy[0])
	if e != nil {
		return herdr.Delivery{}, e
	}
	prompt, e = reviewprocess.InteractiveProviderPrompt(h.TipsCheckout, prompt, policy[0])
	if e != nil {
		return herdr.Delivery{}, e
	}
	return gateway.DeliverBound(identity, prompt)
}
func (h *LiveHandoffs) ReviewValidation(run *store.WatcherRun, r PRReality, keys []string) (herdr.Delivery, error) {
	prompt, e := h.Prompts.BuildValidation(run, r, keys)
	if e != nil {
		return herdr.Delivery{}, e
	}
	return h.sendEngineerPrompt(run, prompt)
}
func (h *LiveHandoffs) ReviewFix(run *store.WatcherRun, r PRReality, keys []string) (herdr.Delivery, error) {
	prompt, e := h.Prompts.BuildFix(run, r, keys)
	if e != nil {
		return herdr.Delivery{}, e
	}
	return h.sendEngineerPrompt(run, prompt)
}
func (h *LiveHandoffs) CIClassification(run *store.WatcherRun, r PRReality, keys []string) (herdr.Delivery, error) {
	prompt, e := h.Prompts.BuildCIClassification(run, r, keys)
	if e != nil {
		return herdr.Delivery{}, e
	}
	return h.sendEngineerPrompt(run, prompt)
}
func (h *LiveHandoffs) CIFix(run *store.WatcherRun, r PRReality, keys []string) (herdr.Delivery, error) {
	prompt, e := h.Prompts.BuildCIFix(run, r, keys)
	if e != nil {
		return herdr.Delivery{}, e
	}
	return h.sendEngineerPrompt(run, prompt)
}
func (h *LiveHandoffs) Conflict(run *store.WatcherRun, r PRReality) (herdr.Delivery, error) {
	prompt, e := h.Prompts.BuildConflict(run, r, cleanup.ResolveWorktree(run, h.Repositories), h.Repositories[run.Repository].DefaultBranch)
	if e != nil {
		return herdr.Delivery{}, e
	}
	return h.sendEngineerPrompt(run, prompt)
}

func liveHerdr(session, engine, serviceCwd string) (watcherHerdr, error) {
	return herdr.New(session, engine, os.LookupEnv, nil, nil, serviceCwd)
}

func liveHerdrFactory(env runtimeenv.Environment, serviceCwd string) func(string, string) (watcherHerdr, error) {
	return func(session, engine string) (watcherHerdr, error) {
		return herdr.NewWithEnvironment(session, engine, env, nil, serviceCwd)
	}
}
