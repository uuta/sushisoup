package pmservice

import (
	"github.com/uuta/sushisoup/internal/store"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestUnmanagedServerBlocksPM(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(map[bool]string{true: "open", false: "deliver"}[first], func(t *testing.T) {
			w, db, _, cfg, run, job, id := handoffFixture(t)
			if first {
				for _, field := range id.Fields {
					run.Set("herdr_"+field.Key, nil)
				}
				object(run.Get("metadata")).Set("engineer_terminal_backend", "herdr")
			} else {
				db.EXPECT().PMRecordTerminal(fixtureRow[store.PMRun](t, run), passID, (*herdr.SessionIdentity)(nil), mock.MatchedBy(func(receipt *store.DeliveryReceipt) bool {
					return receipt.State == "not_attempted" && receipt.Error == "unmanaged_server"
				})).Return(nil, nil).Once()
			}
			reads := 0
			gateway, err := herdr.New("unit-session", "codex", nil, func(args []string, _ time.Duration) (string, string, int, error) {
				reads++
				require.Equal(t, []string{"--session", "unit-session", "status", "server", "--json"}, args)
				return `{"running":true}`, "", 0, nil
			}, nil, w.serviceCwd)
			require.NoError(t, err)
			gateway.Launchctl = func() (string, error) { return "last exit code = 1\nsecret = private", nil }
			w.d.NewHerdr = func(string, string, string) (Herdr, error) { return gateway, nil }
			db.EXPECT().PMExpire().Return(nil).Once()
			db.EXPECT().PMRuns().Return(fixtureRows[store.PMRun](t, []*pyjson.Object{run}), nil).Once()
			db.EXPECT().ReadPMRun(fixtureRunID(1)).RunAndReturn(func(string) (*store.PMRun, error) { return fixtureRow[store.PMRun](t, run), nil }).Times(3)
			db.EXPECT().PMFailures(fixtureRunID(1)).Return(nil, nil).Once()
			db.EXPECT().PMEffects(fixtureRunID(1)).Return(fixtureRows[store.PMStep](t, []*pyjson.Object{job}), nil).Once()
			db.EXPECT().PMBeginEffect(passID).Return(fixtureRow[store.PMStep](t, job), nil).Once()
			const reason = "sushisoup の Herdr サーバーが launchd のジョブで動いていない。`herdr --session \"$SUSHISOUP_HERDR_SESSION\" server stop` で止めると launchd が正しいサーバーを起動する"
			db.EXPECT().PMBlock(passID, mock.Anything, "unmanaged_server", false, mock.Anything).Run(func(_ string, blockReason, _ string, _ bool, receipt *store.DeliveryReceipt) {
				require.Contains(t, blockReason, reason)
				require.NotContains(t, blockReason, "private")
				require.Equal(t, "not_attempted", receipt.State)
				run.Set("status", "blocked")
				run.Set("block_reason", blockReason)
			}).Return(true, nil).Once()
			github := NewMockGitHub(t)
			github.EXPECT().Run(mock.Anything).Return(gh.Result{}).Once()
			w.d.GH = github
			w.d.Lookup = func(string) (string, bool) { return "", false }
			_, err = w.pass([]config.Repository{cfg})
			require.NoError(t, err)
			require.Equal(t, "blocked", run.Get("status"))
			require.Contains(t, run.Get("block_reason"), reason)
			require.Equal(t, 1, reads)
		})
	}
}
