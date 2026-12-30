// Package monitor observes persisted workflow timing without changing workflow state.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

type Store interface {
	RegisterRunTransitionAlerts(context.Context, []string) error
	BlockedMonitorEvents(context.Context, []string) ([]store.BlockedMonitorEvent, error)
	MonitorObservations(context.Context, []string, func(store.MonitorRun, []store.HistoryEvent, time.Time) error) error
	RegisterMonitor(context.Context, store.MonitorNotification) (bool, error)
	PendingMonitor(context.Context, []string) ([]string, error)
	DeliverMonitor(context.Context, string, string, func(string, string) *slack.DeliveryError) (string, error)
	Close()
}

type Observation struct {
	Run            store.MonitorRun
	ObservedAt     time.Time
	Partial        bool
	PartialSince   time.Time
	Metrics        map[string]float64
	MetricPartials map[string]bool
	EpisodeIDs     map[string]int64
}
type Outcome struct{ Runs, Violations, Delivered, Deduplicated, Failed, Uncertain int }

func (o Outcome) String() string {
	return fmt.Sprintf("runs=%d violations=%d delivered=%d deduplicated=%d failed=%d uncertain=%d", o.Runs, o.Violations, o.Delivered, o.Deduplicated, o.Failed, o.Uncertain)
}

// Match timedelta.total_seconds(): quantize each interval to microseconds before
// converting to float, then add cumulative intervals in event order.
func interval(start, end time.Time) float64 {
	return max(0, float64(end.UnixMicro()-start.UnixMicro())/1e6)
}
func Calculate(run store.MonitorRun, history []store.HistoryEvent, now time.Time) (Observation, error) {
	o := Observation{Run: run, ObservedAt: now}
	events := slices.Clone(history)
	slices.SortStableFunc(events, func(a, b store.HistoryEvent) int {
		if n := a.At.Compare(b.At); n != 0 {
			return n
		}
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	if len(events) == 0 {
		return o, errors.New("run has no transition history")
	}
	origin := events[0]
	o.Partial = origin.Kind == "baseline"
	if o.Partial {
		o.PartialSince = origin.At
	}
	var current, generation *store.HistoryEvent
	for i := len(events) - 1; i >= 0; i-- {
		e := &events[i]
		if current == nil && e.Status == run.Status && (e.Kind == "initial" || e.Kind == "baseline" || e.Previous == nil || *e.Previous != e.Status) {
			current = e
		}
		if generation == nil && e.Generation == run.Generation && (e.Kind == "initial" || e.Kind == "baseline" || e.Kind == "reclaim") {
			generation = e
		}
	}
	if current == nil || generation == nil {
		return o, errors.New("missing current status or generation history")
	}
	blocked := 0.0
	ready := now
	foundReady := false
	for i, e := range events {
		end := now
		if i+1 < len(events) {
			end = events[i+1].At
		}
		if e.Status == "blocked" {
			blocked += interval(e.At, end)
		}
		if !foundReady && e.Status == "ready_to_merge" && (e.Previous == nil || *e.Previous != "ready_to_merge") {
			ready = e.At
			foundReady = true
		}
	}
	o.Metrics = map[string]float64{"total_elapsed": interval(origin.At, now), "current_stage_dwell": interval(current.At, now), "cumulative_blocked": blocked, "generation_elapsed": interval(generation.At, now), "initial_to_ready_to_merge": interval(origin.At, ready)}
	o.MetricPartials = map[string]bool{"total_elapsed": o.Partial, "current_stage_dwell": current.Kind == "baseline", "cumulative_blocked": o.Partial, "generation_elapsed": generation.Kind == "baseline", "initial_to_ready_to_merge": o.Partial}
	o.EpisodeIDs = map[string]int64{"total_elapsed": origin.ID, "current_stage_dwell": current.ID, "cumulative_blocked": origin.ID, "generation_elapsed": generation.ID, "initial_to_ready_to_merge": origin.ID}
	return o, nil
}

func Duration(seconds int64) string {
	days, remainder := seconds/86400, seconds%86400
	hours, remainder := remainder/3600, remainder%3600
	minutes, secs := remainder/60, remainder%60
	var parts []string
	if days != 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours != 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if minutes != 0 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
	}
	if secs != 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%ds", secs))
	}
	return strings.Join(parts, " ")
}
func BuildAlert(o Observation, threshold config.MonitorThreshold) *store.MonitorNotification {
	return buildAlert(o, threshold, func(status string) bool {
		return len(threshold.Statuses) == 0 || slices.Contains(threshold.Statuses, status)
	})
}

func buildAlert(o Observation, threshold config.MonitorThreshold, matchesStatus func(string) bool) *store.MonitorNotification {
	value, exists := o.Metrics[threshold.Rule]
	limit, _ := threshold.Seconds.Float64()
	if !exists || value < limit || (matchesStatus != nil && !matchesStatus(o.Run.Status)) {
		return nil
	}
	seconds, err := threshold.Seconds.Int64()
	if err != nil {
		return nil
	} // Larger thresholds exceed any representable persisted interval.
	episode := o.EpisodeIDs[threshold.Rule]
	episodeKey := fmt.Sprintf("episode:%d", episode)
	if threshold.Rule == "generation_elapsed" {
		episodeKey = "generation:" + o.Run.Generation
	}
	n := &store.MonitorNotification{Key: strings.Join([]string{o.Run.ID, episodeKey, threshold.Rule, threshold.Level}, ":"), RunID: o.Run.ID, Generation: o.Run.Generation, EpisodeID: episode, Rule: threshold.Rule, Level: threshold.Level, Threshold: seconds, Observed: int64(value), Partial: o.Partial, Runner: o.Run.Runner, Machine: o.Run.Machine}
	history := "history: complete"
	if o.Partial && !o.PartialSince.IsZero() {
		if o.MetricPartials[threshold.Rule] {
			history = "history: partial; duration is at least since " + store.PythonTimestamp(o.PartialSince)
		} else {
			history = "history: partial; this interval began after baseline"
		}
	}
	task := fmt.Sprintf("%s#%d\n%s\nstage: %s", o.Run.Repo, o.Run.Issue, store.TaskIssueURL(o.Run.Repo, o.Run.Issue), o.Run.Status)
	if !store.HasWritableTaskIssue(o.Run.SourceRepository) {
		task = fmt.Sprintf("run: %s\nsource: %s\nbase: %s\nstatus: %s", o.Run.ID, store.TaskIssueURL(o.Run.SourceRepository, o.Run.Issue), o.Run.Base, o.Run.Status)
	}
	n.Message = fmt.Sprintf("sushisoup workflow monitor [%s]\n%s\nrule: %s\nobserved: %s\nthreshold: %s\norchestration generation: %s\n%s", threshold.Level, task, threshold.Rule, Duration(n.Observed), Duration(seconds), o.Run.Generation, history)
	return n
}

func prepareStatusFilters(ctx context.Context, thresholds []config.MonitorThreshold) ([]func(string) bool, error) {
	type statusList struct {
		first  *string
		length int
	}
	shared := make(map[statusList]func(string) bool)
	filters := make([]func(string) bool, len(thresholds))
	for i, threshold := range thresholds {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		statuses := threshold.Statuses
		if len(statuses) == 0 {
			continue
		}
		// YAML aliases share a list. Include the length for callers using subslices.
		key := statusList{first: &statuses[0], length: len(statuses)}
		filter, ok := shared[key]
		if !ok {
			allowed := make(map[string]struct{})
			for _, status := range statuses {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				allowed[status] = struct{}{}
			}
			filter = func(status string) bool {
				_, matches := allowed[status]
				return matches
			}
			shared[key] = filter
		}
		filters[i] = filter
	}
	return filters, ctx.Err()
}

func Once(ctx context.Context, s Store, repos []string, thresholds []config.MonitorThreshold, url string, post func(string, string) *slack.DeliveryError, stderr io.Writer) (Outcome, error) {
	var outcome Outcome
	var observations []Observation
	err := s.MonitorObservations(ctx, repos, func(run store.MonitorRun, history []store.HistoryEvent, now time.Time) error {
		if len(history) == 0 {
			fmt.Fprintln(stderr, "workflow monitor: skipped run with no transition history")
			return nil
		}
		o, err := Calculate(run, history, now)
		if err != nil {
			return err
		}
		observations = append(observations, o)
		return nil
	})
	if err != nil {
		return outcome, err
	}
	outcome.Runs = len(observations)
	var statusFilters []func(string) bool
	if outcome.Runs != 0 {
		statusFilters, err = prepareStatusFilters(ctx, thresholds)
		if err != nil {
			return outcome, err
		}
	}
	for _, o := range observations {
		for i, t := range thresholds {
			alert := buildAlert(o, t, statusFilters[i])
			if alert == nil {
				continue
			}
			outcome.Violations++
			inserted, err := s.RegisterMonitor(ctx, *alert)
			if err != nil {
				return outcome, err
			}
			if !inserted {
				outcome.Deduplicated++
			}
		}
	}
	events, err := s.BlockedMonitorEvents(ctx, repos)
	if err != nil {
		return outcome, err
	}
	for _, event := range events {
		outcome.Violations++
		inserted, err := s.RegisterMonitor(ctx, BuildBlockedAlert(event))
		if err != nil {
			return outcome, err
		}
		if !inserted {
			outcome.Deduplicated++
		}
	}
	if err := s.RegisterRunTransitionAlerts(ctx, repos); err != nil {
		return outcome, err
	}
	pending, err := s.PendingMonitor(ctx, repos)
	if err != nil {
		return outcome, err
	}
	for _, key := range pending {
		result, err := s.DeliverMonitor(ctx, key, url, post)
		if err != nil {
			return outcome, err
		}
		switch result {
		case "delivered":
			outcome.Delivered++
		case "failed":
			outcome.Failed++
		case "uncertain":
			outcome.Uncertain++
		default:
			outcome.Deduplicated++
		}
	}
	return outcome, nil
}
