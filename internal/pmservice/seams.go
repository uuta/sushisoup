package pmservice

import (
	"encoding/json"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
	"time"
)

type GitHub interface{ Run([]string) gh.Result }
type Model interface {
	Run(reviewprocess.Options) (any, error)
}
type Slack interface {
	Post(string, string) *slack.DeliveryError
}
type Herdr interface {
	WorkspaceSnapshot() (*herdr.WorkspaceSnapshot, error)
	CloseBoundWorkspace(herdr.SessionIdentity, string, *herdr.WorkspaceSnapshot) (string, string, error)
	ObserveBoundSession(herdr.SessionIdentity) (string, error)
	Open(string, string) (herdr.Opened, error)
	Rollback(herdr.Opened) error
	PrepareBoundEnvironment(herdr.SessionIdentity, string, string, string) error
	StartBound(herdr.SessionIdentity, []string) error
	DeliverBound(herdr.SessionIdentity, string) (herdr.Delivery, error)
}
type TriageTx interface {
	PMEnqueueReviewTriage(*store.PMRun, string, json.RawMessage) error
}
type txStore struct{ *store.Store }

func (s txStore) ApplyCurrentResult(r string, i int, id, head string, fn func(TriageTx, *store.PMRun, *store.AppliedReviewResult) error, growth ...store.MeasureReviewGrowth) (*store.AppliedReviewResult, error) {
	return s.Store.ApplyCurrentResult(r, i, id, head, func(tx *store.ReviewTx, run *store.PMRun, result *store.AppliedReviewResult) error {
		return fn(tx, run, result)
	}, growth...)
}
func duration(value, fallback time.Duration) time.Duration {
	if value == 0 {
		return fallback
	}
	return value
}
