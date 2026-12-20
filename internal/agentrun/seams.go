package agentrun

import (
	"context"

	"encoding/json"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

type GitHub interface{ Run([]string) gh.Result }
type DirectGitHub interface {
	Run([]string) (gh.Result, error)
}
type DirectFunc func([]string) (gh.Result, error)

func (f DirectFunc) Run(args []string) (gh.Result, error) { return f(args) }

type Slack interface {
	Post(string, string) *slack.DeliveryError
}
type AnchorTx interface {
	ReviewOptions() (json.RawMessage, error)
	AnchorPrepared(string, string, store.PreparedReviewInput) error
}
type Store interface {
	ReadPMRun(string, int) (*store.PMRun, error)
	CommandResume(string, int, bool, string, string) (*store.ResumeResult, error)
	CommandMarkBlocked(string, int, string) (*store.PMRun, error)
	CommandMarkPROpen(string, int, int, *string, ...func(gh.ResidualPR) error) (*store.PMRun, error)
	CommandCurrentResult(string, int) (*store.CurrentReviewResult, error)
	ReadCIFailures(string, int) ([]*store.CIFailure, error)
	CommandClassifyCI(string, int, string, string, string, []string, string) (*store.CIFailure, error)
	SetVerifiedModel(context.Context, string, string, string, string) error
	ModelSettings(context.Context, string, []string, ...func(*store.ModelSettingsSnapshot) error) (*store.ModelSettingsSnapshot, error)
	SubmitEngineer(store.EngineerReport, bool) (*store.EngineerAcknowledgment, bool, error)
	BlockEngineerRejection(string, int, string, string, string) (*store.PMRun, error)
	EngineerStep(string) (*store.PMStep, error)
	EngineerPlanning(string, int, string, bool) (*store.EngineerPlan, error)
	ReviewLatestCompleted(string, int, string) (*store.ReviewExecution, error)
	ReviewDispositionHistory(string, int, string) (json.RawMessage, error)
	ReviewLineageStandard(string, int) (bool, error)
	LockPMRun(string, int, func(AnchorTx, *store.PMRun) error) error
	ApplyCurrentResult(string, int, string, string, func(*store.ReviewTx, *store.PMRun, *store.AppliedReviewResult) error, ...store.MeasureReviewGrowth) (*store.AppliedReviewResult, error)
	Close()
}
type txStore struct{ *store.Store }

func (s txStore) LockPMRun(r string, i int, fn func(AnchorTx, *store.PMRun) error) error {
	return s.Store.LockPMRun(r, i, func(tx *store.ReviewTx, run *store.PMRun) error { return fn(tx, run) })
}
