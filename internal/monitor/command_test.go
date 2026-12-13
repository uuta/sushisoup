package monitor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

func TestRun(t *testing.T) {
	const enabled = `"workflow_monitor":{"enabled":true,"slack_webhook_env":"MONITOR_WEBHOOK","thresholds":[{"rule":"total_elapsed","level":"warning","seconds":1}]}`
	for _, tc := range []struct {
		name, body, webhook string
		code                int
		open, work          bool
		want                string
	}{
		{name: "monitor-cli-missing-once", code: 2, want: "--config and --once are required"},
		{name: "monitor-cli-missing-config", code: 2, want: "--config and --once are required"},
		{name: "monitor-cli-disabled", body: `{"workflow_monitor":{"enabled":false}}`, want: "workflow monitor: disabled\n"},
		{name: "monitor-cli-absent-monitor", body: `{"repositories":"broken"}`, want: "workflow monitor: disabled\n"},
		{name: "monitor-cli-webhook-unset", code: 2, want: "Slack destination env MONITOR_WEBHOOK is unset"},
		{name: "monitor-cli-webhook-blank", webhook: "   ", code: 2, want: "Slack destination env MONITOR_WEBHOOK is unset"},
		{name: "monitor-cli-config-error", body: `{"workflow_monitor":{"enabled":true}}`, code: 1, want: "requires at least one threshold"},
		{name: "monitor-cli-repositories-error", body: `{"repositories":"broken",` + enabled + `}`, webhook: "url", code: 1, want: "missing 'repositories' list"},
		{name: "monitor-cli-repositories-disabled", body: `{"repositories":"broken","workflow_monitor":{"enabled":false}}`, want: "workflow monitor: disabled\n"},
		{name: "monitor-cli-repositories-webhook-unset", body: `{"repositories":"broken",` + enabled + `}`, code: 2, want: "Slack destination env MONITOR_WEBHOOK is unset"},
		{name: "monitor-identity-SUSHISOUP_RUNNER_ID-", webhook: "url", open: true, code: 2, want: "workflow monitor: failed (*store.IdentityError)\n"},
		{name: "success", webhook: " url ", open: true, work: true, want: "workflow monitor: runs=0 violations=0 delivered=0 deduplicated=1 failed=0 uncertain=0\n"},
		{name: "pass-error", webhook: "url", open: true, work: true, code: 2, want: "workflow monitor: failed (*errors.errorString)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			body := tc.body
			if body == "" {
				body = `{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main"},{"full_name":"o/disabled","workspace_root":"/w","default_branch":"main","enabled":false}],` + enabled + `}`
			}
			require.NoError(t, os.WriteFile(path, []byte(body), 0600))
			s := NewMockStore(t)
			opened := false
			d := Dependencies{Lookup: func(k string) string { require.Equal(t, "MONITOR_WEBHOOK", k); return tc.webhook }, Open: func(context.Context) (Store, error) {
				opened = true
				if !tc.work {
					return nil, &store.IdentityError{Reason: "secret database destination"}
				}
				return s, nil
			}}
			if tc.work {
				s.EXPECT().Close().Once()
				e := error(nil)
				if tc.name == "pass-error" {
					e = errors.New("secret webhook and database")
				}
				s.EXPECT().MonitorObservations(mock.Anything, []string{"o/r"}, mock.Anything).Return(e).Once()
				if e == nil {
					s.EXPECT().BlockedMonitorEvents(mock.Anything, []string{"o/r"}).Return(nil, nil).Once()
					s.EXPECT().RegisterRunTransitionAlerts(mock.Anything, []string{"o/r"}).Return(nil).Once()
					s.EXPECT().PendingMonitor(mock.Anything, []string{"o/r"}).Return([]string{"pending"}, nil).Once()
					s.EXPECT().DeliverMonitor(mock.Anything, "pending", "url", mock.Anything).Return("deduplicated", nil).Once()
				}
			}
			args := []string{"--config", path, "--once"}
			if tc.name == "monitor-cli-missing-once" {
				args = args[:2]
			}
			if tc.name == "monitor-cli-missing-config" {
				args = []string{"--once"}
			}
			var out, stderr bytes.Buffer
			require.Equal(t, tc.code, Run(args, d, &out, &stderr))
			require.Empty(t, out.String())
			require.Equal(t, tc.open, opened)
			require.Contains(t, stderr.String(), tc.want)
			require.NotContains(t, stderr.String(), "secret")
		})
	}
}

func TestRunDeliversPendingWithSharedYAMLStatusFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	body := "statuses: &statuses [" + strings.Repeat("engineering, ", 256) + "reviewing]\n" + `repositories:
  - {full_name: o/r, workspace_root: /repo, default_branch: main}
workflow_monitor:
  enabled: true
  thresholds:
    - {rule: current_stage_dwell, level: warning, seconds: 1, statuses: *statuses}
    - {rule: current_stage_dwell, level: critical, seconds: 2, statuses: *statuses}
`
	require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	s := NewMockStore(t)
	repos := []string{"o/r"}
	s.EXPECT().MonitorObservations(mock.Anything, repos, mock.Anything).RunAndReturn(func(_ context.Context, _ []string, visit func(store.MonitorRun, []store.HistoryEvent, time.Time) error) error {
		for _, status := range []string{"fixing", "engineering"} {
			history := []store.HistoryEvent{event(1, 0, "", status, "", gen1, "initial")}
			if err := visit(run(status, gen1), history, start.Add(10*time.Second)); err != nil {
				return err
			}
		}
		return nil
	}).Once()
	warning := s.EXPECT().RegisterMonitor(mock.Anything, mock.MatchedBy(func(n store.MonitorNotification) bool {
		return n.Level == "warning" && n.Observed == 10 && strings.Contains(n.Message, "stage: engineering\n")
	})).Return(true, nil).Once()
	critical := s.EXPECT().RegisterMonitor(mock.Anything, mock.MatchedBy(func(n store.MonitorNotification) bool {
		return n.Level == "critical" && n.Observed == 10 && strings.Contains(n.Message, "stage: engineering\n")
	})).Return(true, nil).Once()
	s.EXPECT().BlockedMonitorEvents(mock.Anything, repos).Return(nil, nil).Once()
	s.EXPECT().RegisterRunTransitionAlerts(mock.Anything, repos).Return(nil).Once()
	pending := s.EXPECT().PendingMonitor(mock.Anything, repos).Return([]string{"already-pending"}, nil).Once()
	delivery := s.EXPECT().DeliverMonitor(mock.Anything, "already-pending", "fixture-webhook", mock.Anything).RunAndReturn(
		func(_ context.Context, _ string, url string, post func(string, string) *slack.DeliveryError) (string, error) {
			require.Nil(t, post(url, "pending alert"))
			return "delivered", nil
		}).Once()
	mock.InOrder(warning, critical, pending, delivery)
	s.EXPECT().Close().Once()

	posted := false
	d := Dependencies{
		Lookup: func(string) string { return "fixture-webhook" },
		Open:   func(context.Context) (Store, error) { return s, nil },
		Post: func(url, message string) *slack.DeliveryError {
			require.Equal(t, "fixture-webhook", url)
			require.Equal(t, "pending alert", message)
			posted = true
			return nil
		},
	}
	var out, stderr bytes.Buffer
	require.Zero(t, Run([]string{"--config", path, "--once"}, d, &out, &stderr), stderr.String())
	require.True(t, posted)
	require.Contains(t, stderr.String(), "runs=2 violations=2 delivered=1")
}

func TestLaunchdAlertBeforeDatabaseFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main"}],"workflow_monitor":{"enabled":true,"slack_webhook_env":"HOOK","thresholds":[{"rule":"total_elapsed","level":"warning","seconds":1}]}}`), 0600))
	for _, fail := range []bool{false, true} {
		posted := false
		d := Dependencies{
			Lookup:          func(string) string { return "private-webhook" },
			LaunchdFailures: func(context.Context) []string { return []string{"local.sushisoup.launcher"} },
			Post: func(url, message string) *slack.DeliveryError {
				posted = true
				require.Equal(t, "private-webhook", url)
				require.Contains(t, message, "local.sushisoup.launcher last exit code = 78: EX_CONFIG")
				require.NotContains(t, message, "private")
				if fail {
					return &slack.DeliveryError{Name: "HTTPError", Definite: true}
				}
				return nil
			},
			Open: func(context.Context) (Store, error) {
				require.True(t, posted)
				return nil, errors.New("private database details")
			},
		}
		var out bytes.Buffer
		require.Equal(t, 2, Run([]string{"--config", path, "--once"}, d, &out, &out))
		require.Contains(t, out.String(), "EX_CONFIG")
		require.NotContains(t, out.String(), "private")
		require.Equal(t, fail, bytes.Contains(out.Bytes(), []byte("launchd alert failed (HTTPError)")))
	}
}
