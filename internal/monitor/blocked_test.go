package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

func TestBlockKind(t *testing.T) {
	for _, tc := range []struct{ reason, kind string }{
		{"Owner decision: choose a scope", "オーナーの判断待ち"},
		{`The Issue explicitly reserves the choice between "Hello" and "Hi" for the owner and prohibits guessing.`, "オーナーの判断待ち"},
		{"Ask the owner which wording to use", "オーナーの判断待ち"},
		{"PR review comments need user judgment before automated handling", "オーナーの判断待ち"},
		{"local review is blocked (product)", "オーナーの判断待ち"},
		{"permission required", "オーナーの判断待ち"},
		{"オーナーの承認待ち", "オーナーの判断待ち"},
		{"local review fix-round budget (5) is exhausted", "修正回数の上限"},
		{"valid must-fix PR review comments remain after the automated fix attempt", "修正回数の上限"},
		{"Required CI engineering remediation reached its bounded limit (2/2)", "修正回数の上限"},
		{"GitHub rate limit", "一時的な障害"},
		{"connection refused", "一時的な障害"},
		{"request timed out", "一時的な障害"},
		{"Engineer report rejected: invalid evidence", "その他"},
		{"uncertain writer: inspect before retrying", "その他"},
		{"", "その他"},
	} {
		t.Run(tc.reason, func(t *testing.T) { require.Equal(t, tc.kind, BlockKind(tc.reason, "")) })
	}
}

func TestBlockedAlertSnapshotAndBounds(t *testing.T) {
	pr := 7
	e := store.BlockedMonitorEvent{Run: run("blocked", gen1), HistoryID: 42, Reason: "Owner decision: " + strings.Repeat("界", 400), PR: &pr}
	n := BuildBlockedAlert(e)
	require.Equal(t, e.Run.ID+":blocked:42", n.Key)
	require.Equal(t, int64(42), n.EpisodeID)
	require.Contains(t, n.Message, "o/r#77\nPR #7\n種類: オーナーの判断待ち\nreason: Owner decision: ")
	require.Contains(t, n.Message, "…\nhttps://github.com/o/r/issues/77")
	require.NotContains(t, n.Message, strings.Repeat("界", 301))
	e.Reason = "\n\t"
	e.PR = nil
	n = BuildBlockedAlert(e)
	require.Contains(t, n.Message, "PR: 未作成")
	require.Contains(t, n.Message, "reason: (no block_reason recorded)")
}

func TestBlockedTransitionsDeliveredOnce(t *testing.T) {
	// A local Slack HTTP boundary proves the service passes each stored event to
	// delivery, including a same-reason re-block with the same generation.
	var messages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Text string }
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		messages = append(messages, payload.Text)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx := context.Background()
	repos := []string{"o/r"}
	s := NewMockStore(t)
	s.EXPECT().MonitorObservations(mock.Anything, repos, mock.Anything).Return(nil).Times(3)
	e := store.BlockedMonitorEvent{Run: run("blocked", gen1), HistoryID: 2, Reason: "Owner decision"}
	e2 := e
	e2.HistoryID = 4
	s.EXPECT().BlockedMonitorEvents(mock.Anything, repos).Return([]store.BlockedMonitorEvent{e}, nil).Once()
	s.EXPECT().BlockedMonitorEvents(mock.Anything, repos).Return([]store.BlockedMonitorEvent{e}, nil).Once()
	s.EXPECT().BlockedMonitorEvents(mock.Anything, repos).Return([]store.BlockedMonitorEvent{e, e2}, nil).Once()
	n, n2 := BuildBlockedAlert(e), BuildBlockedAlert(e2)
	s.EXPECT().RegisterMonitor(mock.Anything, n).Return(true, nil).Once()
	s.EXPECT().RegisterMonitor(mock.Anything, n).Return(false, nil).Times(2)
	s.EXPECT().RegisterMonitor(mock.Anything, n2).Return(true, nil).Once()
	s.EXPECT().RegisterRunTransitionAlerts(mock.Anything, repos).Return(nil).Once()
	s.EXPECT().PendingMonitor(mock.Anything, repos).Return([]string{n.Key}, nil).Once()
	s.EXPECT().RegisterRunTransitionAlerts(mock.Anything, repos).Return(nil).Once()
	s.EXPECT().PendingMonitor(mock.Anything, repos).Return(nil, nil).Once()
	s.EXPECT().RegisterRunTransitionAlerts(mock.Anything, repos).Return(nil).Once()
	s.EXPECT().PendingMonitor(mock.Anything, repos).Return([]string{n2.Key}, nil).Once()
	for _, alert := range []store.MonitorNotification{n, n2} {
		s.EXPECT().DeliverMonitor(mock.Anything, alert.Key, server.URL, mock.Anything).RunAndReturn(func(_ context.Context, _, url string, post func(string, string) *slack.DeliveryError) (string, error) {
			require.Nil(t, post(url, alert.Message))
			return "delivered", nil
		}).Once()
	}
	for _, delivered := range []int{1, 0, 1} {
		got, err := Once(ctx, s, repos, nil, server.URL, slack.Post, &bytes.Buffer{})
		require.NoError(t, err)
		require.Equal(t, delivered, got.Delivered)
	}
	require.Equal(t, []string{n.Message, n2.Message}, messages)
}

func TestBlockedMonitorErrors(t *testing.T) {
	for _, stage := range []string{"events", "register"} {
		t.Run(stage, func(t *testing.T) {
			s := NewMockStore(t)
			sentinel := errors.New("failed")
			s.EXPECT().MonitorObservations(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			var events []store.BlockedMonitorEvent
			var err error
			if stage == "events" {
				err = sentinel
			} else {
				events = []store.BlockedMonitorEvent{{Run: run("blocked", gen1)}}
				s.EXPECT().RegisterMonitor(mock.Anything, mock.Anything).Return(false, sentinel).Once()
			}
			s.EXPECT().BlockedMonitorEvents(mock.Anything, mock.Anything).Return(events, err).Once()
			_, err = Once(context.Background(), s, []string{"o/r"}, nil, "url", nil, &bytes.Buffer{})
			require.ErrorIs(t, err, sentinel)
		})
	}
}

func TestBlockedHumanAttentionOverridesWording(t *testing.T) {
	for _, reason := range []string{
		`The Issue explicitly reserves the choice between "Hello" and "Hi" for the owner and prohibits guessing.`,
		"A choice is required", "request timed out", "",
	} {
		e := store.BlockedMonitorEvent{Run: run("blocked", gen1), HistoryID: 5, Reason: reason, Source: "human_attention"}
		require.Contains(t, BuildBlockedAlert(e).Message, "種類: オーナーの判断待ち")
	}
	require.Equal(t, "その他", BlockKind("A choice is required", ""))
	require.Equal(t, "その他", BlockKind("A choice is required", "unknown"))
	require.Equal(t, "一時的な障害", BlockKind("request timed out", ""))
}

func TestExternalBlockedSlackNamesApprovedCoordinates(t *testing.T) {
	event := store.BlockedMonitorEvent{
		Run:       store.MonitorRun{ID: "external-run", Repo: "owner/fork", SourceRepository: "upstream/project", Issue: 7, Base: "release", Status: "blocked"},
		HistoryID: 42,
		Reason:    "no checks reported 15 minutes after PR creation",
	}
	got := BuildBlockedAlert(event)
	require.Equal(t, event.Run.ID, got.RunID)
	for _, value := range []string{"external-run", "https://github.com/upstream/project/issues/7", "release", "status: blocked", event.Reason} {
		require.Contains(t, got.Message, value)
	}
	require.NotContains(t, got.Message, "owner/fork/issues/7")
}
