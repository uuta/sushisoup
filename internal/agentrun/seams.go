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
	ResolveRun(context.Context, string, string, int) (store.LauncherRun, error)
	Lock(context.Context, store.Run) error
	Unlock(context.Context, store.Run) error
	ReadPMRun(string) (*store.PMRun, error)
	CommandCancel(string, string, string, func(*store.PMRun, string) (*int, error)) error
	CommandResume(string, bool, string, string) (*store.ResumeResult, error)
	CommandMarkBlocked(string, string) (*store.PMRun, error)
	CommandMarkPROpen(string, int, *string, ...func(gh.ResidualPR) error) (*store.PMRun, error)
	CommandCurrentResult(string) (*store.CurrentReviewResult, error)
	ReadCIFailures(string) ([]*store.CIFailure, error)
	CommandClassifyCI(string, string, string, string, []string, string) (*store.CIFailure, error)
	SetVerifiedModel(context.Context, string, string, string, string) error
	ModelSettings(context.Context, string, []string, ...func(*store.ModelSettingsSnapshot) error) (*store.ModelSettingsSnapshot, error)
	SubmitEngineer(store.EngineerReport, bool) (*store.EngineerAcknowledgment, bool, error)
	BlockEngineerRejection(string, string, string, string) (*store.PMRun, error)
	EngineerStep(string) (*store.PMStep, error)
	EngineerPlanning(string, string, bool) (*store.EngineerPlan, error)
	ReviewLatestCompleted(string, string) (*store.ReviewExecution, error)
	ReviewDispositionHistory(string, string) (json.RawMessage, error)
	ReviewLineageStandard(string) (bool, error)
	LockPMRun(string, func(AnchorTx, *store.PMRun) error) error
	ApplyCurrentResult(string, string, string, func(*store.ReviewTx, *store.PMRun, *store.AppliedReviewResult) error, ...store.MeasureReviewGrowth) (*store.AppliedReviewResult, error)
	Close()
}
type txStore struct{ *store.Store }

func (s txStore) LockPMRun(runID string, fn func(AnchorTx, *store.PMRun) error) error {
	return s.Store.LockPMRun(runID, func(tx *store.ReviewTx, run *store.PMRun) error { return fn(tx, run) })
}
