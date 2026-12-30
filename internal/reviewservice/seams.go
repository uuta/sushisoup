package reviewservice

import (
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/store"
)

type GitHub interface{ Run([]string) gh.Result }
type Model interface {
	Run(reviewprocess.Options) (any, error)
}
type PublishTx interface {
	ExecutionForUpdate(string) (*store.ReviewExecution, error)
	PersistReviewResult(store.ReviewPublication) error
	PublishObsolete(string) error
	PublishComplete(string) error
}
type txStore struct{ *store.Store }

func (s txStore) ReviewLockedRun(r string, i int, fn func(PublishTx, *store.ReviewRunSnapshot) error) error {
	return s.Store.ReviewLockedSnapshot(r, i, func(tx *store.ReviewTx, run *store.ReviewRunSnapshot) error { return fn(tx, run) })
}
