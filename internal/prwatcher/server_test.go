package prwatcher

import (
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestUnmanagedServerBlocksPRWatcher(t *testing.T) {
	for _, kind := range []string{"review_validation", "review_fix", "ci_classification", "ci_fix", "conflict"} {
		t.Run(kind, func(t *testing.T) {
			f := newCITest(t)
			bound := boundPromptRun()
			for _, key := range []string{"session", "workspace_id", "pane_id", "agent_name", "terminal_id"} {
				fixtureSet(f.s.run, "herdr_"+key, bound.Get("herdr_"+key))
				fixtureSet(f.s.current, "herdr_"+key, bound.Get("herdr_"+key))
			}
			reads := 0
			checkout := handoffCheckout(t)
			gateway, err := herdr.New("engineers", "codex", nil, func(args []string, _ time.Duration) (string, string, int, error) {
				reads++
				require.Equal(t, []string{"--session", "engineers", "status", "server", "--json"}, args)
				return `{"running":true}`, "", 0, nil
			}, nil, checkout)
			require.NoError(t, err)
			gateway.Launchctl = func() (string, error) { return "last exit code = 1\nsecret = private", nil }
			f.s.handoffs = &LiveHandoffs{TipsCheckout: checkout, Prompts: testPrompts(), NewHerdr: func(string, string) (Herdr, error) { return gateway, nil }}
			f.claim()
			blocked := fixtureJSON(f.s.current).Copy()
			const reason = "sushisoup の Herdr サーバーが launchd のジョブで動いていない。`herdr --session \"$SUSHISOUP_HERDR_SESSION\" server stop` で止めると launchd が正しいサーバーを起動する"
			write := f.db.EXPECT().MarkBlocked("o/r", 12, mock.Anything, mock.Anything, []string{"fixing"}).RunAndReturn(func(_ string, _ int, blockReason string, mdTyped *store.WatcherMetadata, _ []string) (*store.WatcherRun, error) {
				md := fixtureJSON(mdTyped)
				require.Contains(t, blockReason, reason)
				require.NotContains(t, blockReason, "private")
				receipt := objectOrEmpty(md.Get(deliveryKey))
				require.Equal(t, "not_attempted", receipt.Get("state"))
				require.Equal(t, "unmanaged_server", receipt.Get("terminal_error"))
				blocked.Set("status", "blocked")
				blocked.Set("block_reason", blockReason)
				blocked.Set("metadata", md)

				return fixtureAs[store.WatcherRun](blocked), nil
			}).Once()
			f.n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](blocked), mock.Anything).Return(nil).Once().NotBefore(write)
			f.n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](blocked), true).Return(nil).Once().NotBefore(write)
			delivered, stop, err := f.s.dispatch(kind, nil, fixtureAs[store.WatcherMetadata](pyjson.O()), false)
			require.NoError(t, err)
			require.False(t, delivered)
			require.True(t, stop)
			require.Equal(t, "blocked", fixtureJSON(f.s.current).Get("status"))
			require.Contains(t, fixtureJSON(f.s.current).Get("block_reason"), reason)
			require.Equal(t, 1, reads)
		})
	}
}
