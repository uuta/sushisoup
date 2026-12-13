package monitor

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

type statusFilterCheckContext struct {
	context.Context
	checks int
}

func (ctx *statusFilterCheckContext) Err() error {
	ctx.checks++
	return ctx.Context.Err()
}

func TestPrepareStatusFiltersScansSharedListOnce(t *testing.T) {
	shared := append(slices.Repeat([]string{"engineering"}, 256), "reviewing")
	prefix := shared[:1]
	thresholds := []config.MonitorThreshold{
		threshold("current_stage_dwell", "warning", "1", shared...),
		threshold("current_stage_dwell", "critical", "2", shared...),
		threshold("current_stage_dwell", "notice", "3", prefix...),
		threshold("current_stage_dwell", "info", "4"),
	}
	ctx := &statusFilterCheckContext{Context: t.Context()}
	filters, err := prepareStatusFilters(ctx, thresholds)
	require.NoError(t, err)
	require.Len(t, filters, len(thresholds))
	require.Equal(t, len(thresholds)+len(shared)+len(prefix)+1, ctx.checks)
	for _, matches := range filters[:2] {
		require.True(t, matches("engineering"))
		require.True(t, matches("reviewing"))
		require.False(t, matches("fixing"))
	}
	require.True(t, filters[2]("engineering"))
	require.False(t, filters[2]("reviewing"))
	require.Nil(t, filters[3])
}

func TestMetricThresholds(t *testing.T) {
	for _, rule := range config.MonitorRules {
		for _, below := range []bool{false, true} {
			name := "monitor-metric-" + rule
			if below {
				name = "monitor-below-" + rule
			}
			t.Run(name, func(t *testing.T) {
				o := calculate(t, run("blocked", gen1), []store.HistoryEvent{event(1, 0, "", "blocked", "", gen1, "initial")}, start.Add(10*time.Second))
				seconds := "10"
				if below {
					seconds = "11"
				}
				a := BuildAlert(o, threshold(rule, "warning", seconds))
				if below {
					require.Nil(t, a)
				} else {
					require.NotNil(t, a)
					require.Equal(t, int64(10), a.Observed)
					require.Equal(t, int64(1), a.EpisodeID)
					require.False(t, a.Partial)
				}
			})
		}
	}
}
func TestBaselineAlert(t *testing.T) {
	for _, tc := range []struct {
		name  string
		micro time.Duration
		stamp string
	}{{"000000", 0, "2026-01-01T00:00:00+00:00"}, {"123456", 123456 * time.Microsecond, "2026-01-01T00:00:00.123456+00:00"}} {
		t.Run("monitor-baseline-"+tc.name, func(t *testing.T) {
			h := event(1, 0, "", "engineering", "", gen1, "baseline")
			h.At = h.At.Add(tc.micro)
			o := calculate(t, run("engineering", gen1), []store.HistoryEvent{h}, h.At.Add(10*time.Second))
			a := BuildAlert(o, threshold("total_elapsed", "warning", "1"))
			require.NotNil(t, a)
			require.True(t, a.Partial)
			require.Contains(t, a.Message, "history: partial; duration is at least since "+tc.stamp)
		})
	}
}
func TestOnce(t *testing.T) {
	for _, name := range []string{"outcome-counts", "monitor-threshold-order", "monitor-no-history", "monitor-missing-history-status", "monitor-missing-history-generation", "observation-error", "register-error", "pending-error", "delivery-error"} {
		t.Run(name, func(t *testing.T) {
			s := NewMockStore(t)
			ctx := context.Background()
			repos := []string{"o/r"}
			var stderr bytes.Buffer
			sentinel := errors.New("failure")
			h := []store.HistoryEvent{event(1, 0, "", "engineering", "", gen1, "initial")}
			r := run("engineering", gen1)
			if name == "monitor-missing-history-status" {
				r.Status = "reviewing"
			}
			if name == "monitor-missing-history-generation" {
				r.Generation = gen2
			}
			thresholds := []config.MonitorThreshold{threshold("total_elapsed", "critical", "2"), threshold("total_elapsed", "warning", "1")}
			var callbackErr error
			s.EXPECT().MonitorObservations(mock.Anything, repos, mock.Anything).RunAndReturn(func(_ context.Context, _ []string, visit func(store.MonitorRun, []store.HistoryEvent, time.Time) error) error {
				if name == "observation-error" {
					return sentinel
				}
				if name == "monitor-no-history" {
					h = nil
				}
				callbackErr = visit(r, h, start.Add(10*time.Second))
				return callbackErr
			}).Once()
			early := name == "observation-error" || name == "monitor-missing-history-status" || name == "monitor-missing-history-generation"
			var calls []*mock.Call
			if !early {
				if name != "monitor-no-history" {
					for i, level := range []string{"critical", "warning"} {
						a := BuildAlert(calculate(t, r, h, start.Add(10*time.Second)), thresholds[i])
						require.Equal(t, level, a.Level)
						e := error(nil)
						if name == "register-error" {
							e = sentinel
						}
						c := s.EXPECT().RegisterMonitor(mock.Anything, *a).Return(i == 0, e).Once()
						calls = append(calls, c)
						if e != nil {
							break
						}
					}
				}
				if name != "register-error" {
					s.EXPECT().BlockedMonitorEvents(mock.Anything, repos).Return(nil, nil).Once()
					keys := []string{"delivered", "failed", "uncertain", "deduplicated"}
					if name == "monitor-no-history" {
						keys = nil
					}
					e := error(nil)
					if name == "pending-error" {
						e = sentinel
					}
					s.EXPECT().RegisterRunTransitionAlerts(mock.Anything, repos).Return(nil).Once()
					c := s.EXPECT().PendingMonitor(mock.Anything, repos).Return(keys, e).Once()
					calls = append(calls, c)
					if e == nil {
						for _, key := range keys {
							e := error(nil)
							if name == "delivery-error" {
								e = sentinel
							}
							c := s.EXPECT().DeliverMonitor(mock.Anything, key, "url", mock.Anything).Return(key, e).Once()
							calls = append(calls, c)
							if e != nil {
								break
							}
						}
					}
				}
			}
			mock.InOrder(calls...)
			got, err := Once(ctx, s, repos, thresholds, "url", func(string, string) *slack.DeliveryError { t.Fatal("post belongs to store"); return nil }, &stderr)
			switch name {
			case "monitor-no-history":
				require.NoError(t, err)
				require.Equal(t, Outcome{}, got)
				require.Equal(t, "workflow monitor: skipped run with no transition history\n", stderr.String())
			case "observation-error":
				require.ErrorIs(t, err, sentinel)
				require.Equal(t, Outcome{}, got)
			case "monitor-missing-history-status", "monitor-missing-history-generation":
				require.Error(t, callbackErr)
				require.Error(t, err)
				require.Equal(t, Outcome{}, got)
			case "register-error":
				require.ErrorIs(t, err, sentinel)
				require.Equal(t, Outcome{Runs: 1, Violations: 1}, got)
			case "pending-error", "delivery-error":
				require.ErrorIs(t, err, sentinel)
				require.Equal(t, Outcome{Runs: 1, Violations: 2, Deduplicated: 1}, got)
			default:
				require.NoError(t, err)
				require.Equal(t, Outcome{Runs: 1, Violations: 2, Delivered: 1, Deduplicated: 2, Failed: 1, Uncertain: 1}, got)
				require.Equal(t, "runs=1 violations=2 delivered=1 deduplicated=2 failed=1 uncertain=1", got.String())
			}
		})
	}
}

func TestTransitionScanErrorStopsDelivery(t *testing.T) {
	s := NewMockStore(t)
	failure := errors.New("transition history unavailable")
	repos := []string{"o/r"}
	s.EXPECT().MonitorObservations(mock.Anything, repos, mock.Anything).Return(nil).Once()
	s.EXPECT().BlockedMonitorEvents(mock.Anything, repos).Return(nil, nil).Once()
	s.EXPECT().RegisterRunTransitionAlerts(mock.Anything, repos).Return(failure).Once()
	var stderr bytes.Buffer
	_, err := Once(context.Background(), s, repos, nil, "url", func(string, string) *slack.DeliveryError { t.Fatal("unexpected delivery"); return nil }, &stderr)
	require.ErrorIs(t, err, failure)
}
