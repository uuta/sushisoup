package monitor

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/store"
)

const gen1 = "11111111-1111-4111-8111-111111111111"
const gen2 = "22222222-2222-4222-8222-222222222222"

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func event(id int64, seconds int, previous, status, oldGen, newGen, kind string) store.HistoryEvent {
	e := store.HistoryEvent{ID: id, At: start.Add(time.Duration(seconds) * time.Second), Status: status, Generation: newGen, Kind: kind}
	if previous != "" {
		e.Previous = &previous
	}
	if oldGen != "" {
		e.OldGeneration = &oldGen
	}
	return e
}
func run(status, gen string) store.MonitorRun {
	return store.MonitorRun{ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Repo: "o/r", Issue: 77, Status: status, Generation: gen, Runner: "runner-test", Machine: "machine-test"}
}
func calculate(t *testing.T, r store.MonitorRun, h []store.HistoryEvent, at time.Time) Observation {
	t.Helper()
	o, err := Calculate(r, h, at)
	if err != nil {
		t.Fatal(err)
	}
	return o
}
func threshold(rule, level, seconds string, statuses ...string) config.MonitorThreshold {
	return config.MonitorThreshold{Rule: rule, Level: level, Seconds: json.Number(seconds), Statuses: statuses}
}
func TestCompleteHistory(t *testing.T) {
	h := []store.HistoryEvent{event(1, 0, "", "claimed", "", gen1, "initial"), event(2, 10, "claimed", "engineering", gen1, gen1, "transition"), event(3, 30, "engineering", "blocked", gen1, gen1, "transition"), event(4, 50, "blocked", "engineering", gen1, gen2, "reclaim"), event(5, 80, "engineering", "ready_to_merge", gen2, gen2, "transition"), event(6, 100, "ready_to_merge", "reviewing", gen2, gen2, "transition")}
	// Input order is immaterial; equal timestamps use history ID.
	h[0], h[5] = h[5], h[0]
	o := calculate(t, run("reviewing", gen2), h, start.Add(110*time.Second))
	want := map[string]float64{"total_elapsed": 110, "current_stage_dwell": 10, "cumulative_blocked": 20, "generation_elapsed": 60, "initial_to_ready_to_merge": 80}
	episodes := map[string]int64{"total_elapsed": 1, "current_stage_dwell": 6, "cumulative_blocked": 1, "generation_elapsed": 4, "initial_to_ready_to_merge": 1}
	if o.Partial || !reflect.DeepEqual(o.Metrics, want) || !reflect.DeepEqual(o.EpisodeIDs, episodes) {
		t.Fatalf("observation=%+v", o)
	}
	for _, partial := range o.MetricPartials {
		if partial {
			t.Fatal("complete history marked partial")
		}
	}
}
func TestBaselineAndLaterStage(t *testing.T) {
	h := []store.HistoryEvent{event(10, 0, "", "blocked", "", gen1, "baseline"), event(11, 20, "blocked", "engineering", gen1, gen1, "transition")}
	o := calculate(t, run("engineering", gen1), h, start.Add(50*time.Second))
	if !o.Partial || !o.PartialSince.Equal(start) || o.Metrics["total_elapsed"] != 50 || o.Metrics["current_stage_dwell"] != 30 || o.Metrics["cumulative_blocked"] != 20 || !o.MetricPartials["total_elapsed"] || o.MetricPartials["current_stage_dwell"] {
		t.Fatalf("%+v", o)
	}
	for _, tc := range []struct{ rule, line string }{{"total_elapsed", "history: partial; duration is at least since 2026-01-01T00:00:00+00:00"}, {"current_stage_dwell", "history: partial; this interval began after baseline"}} {
		a := BuildAlert(o, threshold(tc.rule, "warning", "1"))
		if a == nil || !a.Partial || !strings.HasSuffix(a.Message, tc.line) {
			t.Fatalf("%+v", a)
		}
	}
	for _, tc := range []struct {
		at   time.Time
		want string
	}{{start, "2026-01-01T00:00:00+00:00"}, {start.Add(123456 * time.Microsecond), "2026-01-01T00:00:00.123456+00:00"}, {start.In(time.FixedZone("offset", 3600)), "2026-01-01T00:00:00+00:00"}} {
		if got := store.PythonTimestamp(tc.at); got != tc.want {
			t.Errorf("%s want %s", got, tc.want)
		}
	}
}
func TestReadinessAndReclaimKeys(t *testing.T) {
	h := []store.HistoryEvent{event(1, 0, "", "engineering", "", gen1, "initial")}
	before := calculate(t, run("engineering", gen1), h, start.Add(100*time.Second))
	reclaimed := calculate(t, run("engineering", gen2), append(h, event(2, 30, "engineering", "engineering", gen1, gen2, "reclaim")), start.Add(100*time.Second))
	if reclaimed.Metrics["current_stage_dwell"] != 100 || reclaimed.Metrics["generation_elapsed"] != 70 || reclaimed.EpisodeIDs["current_stage_dwell"] != 1 {
		t.Fatal(reclaimed)
	}
	stage := threshold("current_stage_dwell", "warning", "10")
	if BuildAlert(before, stage).Key != BuildAlert(reclaimed, stage).Key {
		t.Fatal("reclaim changed stage key")
	}
	g := threshold("generation_elapsed", "warning", "10")
	if BuildAlert(before, g).Key == BuildAlert(reclaimed, g).Key || !strings.Contains(BuildAlert(reclaimed, g).Key, ":generation:"+gen2+":") {
		t.Fatal("generation key did not rotate")
	}
	h = append(h, event(2, 110, "engineering", "ready_to_merge", gen1, gen1, "transition"), event(3, 120, "ready_to_merge", "reviewing", gen1, gen1, "transition"), event(4, 140, "reviewing", "ready_to_merge", gen1, gen1, "transition"))
	after := calculate(t, run("ready_to_merge", gen1), h, start.Add(150*time.Second))
	lead := threshold("initial_to_ready_to_merge", "warning", "60")
	if before.Metrics[lead.Rule] != 100 || after.Metrics[lead.Rule] != 110 || BuildAlert(before, lead).Key != BuildAlert(after, lead).Key {
		t.Fatal("first readiness did not freeze with one key")
	}
}
func TestAlertThresholdsAndExactMessage(t *testing.T) {
	o := calculate(t, run("engineering", gen1), []store.HistoryEvent{event(1, 0, "", "engineering", "", gen1, "initial")}, start.Add(100*time.Second))
	warning := BuildAlert(o, threshold("current_stage_dwell", "warning", "30", "engineering"))
	critical := BuildAlert(o, threshold("current_stage_dwell", "critical", "90", "engineering"))
	if warning == nil || critical == nil || warning.Key == critical.Key || warning.Key != o.Run.ID+":episode:1:current_stage_dwell:warning" {
		t.Fatal(warning, critical)
	}
	for _, th := range []config.MonitorThreshold{threshold("total_elapsed", "warning", "101"), threshold("current_stage_dwell", "warning", "1", "reviewing"), threshold("absent", "warning", "1"), threshold("total_elapsed", "warning", "999999999999999999999999999999999999999999999999999999999999999")} {
		if BuildAlert(o, th) != nil {
			t.Fatal("unexpected alert", th)
		}
	}
	a := BuildAlert(o, threshold("generation_elapsed", "warning", "10"))
	want := "sushisoup workflow monitor [warning]\no/r#77\nhttps://github.com/o/r/issues/77\nstage: engineering\nrule: generation_elapsed\nobserved: 1m 40s\nthreshold: 10s\norchestration generation: " + gen1 + "\nhistory: complete"
	if a.Message != want || a.Observed != 100 || a.EpisodeID != 1 {
		t.Fatalf("%+v", a)
	}
	// Compare the float before int() truncation.
	o.Metrics["total_elapsed"] = math.Nextafter(100, 0)
	if BuildAlert(o, threshold("total_elapsed", "warning", "100")) != nil {
		t.Fatal("threshold rounded up")
	}
	o.Metrics["total_elapsed"] = 100.999999
	if a := BuildAlert(o, threshold("total_elapsed", "warning", "100")); a == nil || a.Observed != 100 {
		t.Fatal(a)
	}
}
func TestIntervalArithmetic(t *testing.T) {
	if interval(start, start.Add(-time.Microsecond)) != 0 || interval(start, start.Add(1234567*time.Microsecond)) != 1.234567 {
		t.Fatal("interval precision/clamp")
	}
	// Duration.Seconds() changes rounding for this exact microsecond interval.
	micros := int64(9007199254740991)
	end := time.UnixMicro(start.UnixMicro() + micros)
	if got := interval(start, end); got != float64(micros)/1e6 {
		t.Fatal(got)
	}
	h := []store.HistoryEvent{event(1, 0, "", "blocked", "", gen1, "initial"), event(2, 0, "blocked", "engineering", gen1, gen1, "transition"), event(3, 0, "engineering", "blocked", gen1, gen1, "transition"), event(4, 0, "blocked", "engineering", gen1, gen1, "transition")}
	h[1].At = start.Add(100000 * time.Microsecond)
	h[2].At = start.Add(time.Second)
	h[3].At = start.Add(1200000 * time.Microsecond)
	o := calculate(t, run("engineering", gen1), h, start.Add(2*time.Second))
	if got := o.Metrics["cumulative_blocked"]; got != 0.1+float64(0.2) {
		t.Fatalf("must add interval floats in order: %.17g", got)
	}
	// Equal-time ordering must retain the largest history ID as the current episode.
	h = []store.HistoryEvent{event(3, 0, "blocked", "engineering", gen1, gen1, "transition"), event(1, 0, "", "engineering", "", gen1, "initial"), event(2, 0, "engineering", "blocked", gen1, gen1, "transition")}
	if o = calculate(t, run("engineering", gen1), h, start.Add(time.Second)); o.EpisodeIDs["current_stage_dwell"] != 3 {
		t.Fatal(o)
	}
	if o = calculate(t, run("engineering", gen1), h, start.Add(-time.Second)); o.Metrics["total_elapsed"] != 0 || o.Metrics["cumulative_blocked"] != 0 {
		t.Fatal(o)
	}
}
func TestCumulativeBlockedFloatThreshold(t *testing.T) {
	var h []store.HistoryEvent
	for i := 0; i < 10; i++ {
		previous, kind := "engineering", "transition"
		if i == 0 {
			previous, kind = "", "initial"
		}
		enter := event(int64(2*i+1), 0, previous, "blocked", gen1, gen1, kind)
		enter.At = start.Add(time.Duration(2*i) * 100000 * time.Microsecond)
		leave := event(int64(2*i+2), 0, "blocked", "engineering", gen1, gen1, "transition")
		leave.At = enter.At.Add(100000 * time.Microsecond)
		h = append(h, enter, leave)
	}
	o := calculate(t, run("engineering", gen1), h, start.Add(2*time.Second))
	if got := o.Metrics["cumulative_blocked"]; got != 0.9999999999999999 {
		t.Fatalf("interval floats were not accumulated in order: %.17g", got)
	}
	if BuildAlert(o, threshold("cumulative_blocked", "warning", "1")) != nil {
		t.Fatal("rounded blocked duration crossed threshold")
	}
}

func TestMissingHistory(t *testing.T) {
	h := []store.HistoryEvent{event(1, 0, "", "engineering", "", gen1, "initial")}
	for _, tc := range []struct {
		r store.MonitorRun
		h []store.HistoryEvent
	}{{run("engineering", gen1), nil}, {run("reviewing", gen1), h}, {run("engineering", gen2), h}} {
		if _, err := Calculate(tc.r, tc.h, start); err == nil {
			t.Fatal("malformed history accepted")
		}
	}
}
func TestDuration(t *testing.T) {
	for _, tc := range []struct {
		seconds int64
		want    string
	}{{0, "0s"}, {1, "1s"}, {60, "1m"}, {3600, "1h"}, {86400, "1d"}, {90061, "1d 1h 1m 1s"}, {86460, "1d 1m"}, {3661, "1h 1m 1s"}} {
		if got := Duration(tc.seconds); got != tc.want {
			t.Errorf("%d: %s want %s", tc.seconds, got, tc.want)
		}
	}
}
