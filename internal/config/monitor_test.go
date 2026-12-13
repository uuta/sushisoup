package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMonitorDefaultsAndPositiveIntegers(t *testing.T) {
	for _, tc := range []struct {
		body    string
		enabled bool
		env     string
		seconds string
	}{
		{`[]`, false, "SUSHISOUP_SLACK_WEBHOOK_URL", ""},
		{`{"workflow_monitor":null}`, false, "SUSHISOUP_SLACK_WEBHOOK_URL", ""},
		{`{"workflow_monitor":{"enabled":false,"thresholds":[]}}`, false, "SUSHISOUP_SLACK_WEBHOOK_URL", ""},
		{`{"workflow_monitor":{"enabled":true,"slack_webhook_env":" CONTRACT_WEBHOOK ","thresholds":[{"rule":"total_elapsed","level":" warning ","seconds":999999999999999999999999999999999999999999999999}]}}`, true, "CONTRACT_WEBHOOK", "999999999999999999999999999999999999999999999999"},
	} {
		p := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(p, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadWorkflowMonitor(p)
		if err != nil {
			t.Fatal(err)
		}
		if c.Enabled != tc.enabled || c.SlackWebhookEnv != tc.env {
			t.Fatal(c)
		}
		if tc.seconds != "" && (len(c.Thresholds) != 1 || string(c.Thresholds[0].Seconds) != tc.seconds || c.Thresholds[0].Level != "warning") {
			t.Fatal(c)
		}
	}
	for _, seconds := range []string{`true`, `false`, `0`, `-1`, `1.5`, `1e3`, `"1"`, `null`} {
		p := filepath.Join(t.TempDir(), "config.json")
		body := `{"workflow_monitor":{"thresholds":[{"rule":"total_elapsed","level":"warning","seconds":` + seconds + `}]}}`
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWorkflowMonitor(p); err == nil {
			t.Fatalf("accepted seconds=%s", seconds)
		}
	}
}

func TestMonitorValidation(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"mapping", `[]`, "must be a mapping"},
		{"enabled", `{"enabled":1}`, "enabled must be a boolean"},
		{"env", `{"slack_webhook_env":"bad-name"}`, "environment variable name"},
		{"env-type", `{"slack_webhook_env":1}`, "environment variable name"},
		{"threshold-list", `{"thresholds":{}}`, "thresholds must be a list"},
		{"threshold-item", `{"thresholds":[1]}`, "must be a mapping"},
		{"rule", `{"thresholds":[{"rule":"bad"}]}`, "rule must be one of"},
		{"level", `{"thresholds":[{"rule":"total_elapsed","level":" ","seconds":1}]}`, "level must be a non-empty string"},
		{"seconds-bool", `{"thresholds":[{"rule":"total_elapsed","level":"w","seconds":true}]}`, "seconds must be an integer > 0"},
		{"seconds-zero", `{"thresholds":[{"rule":"total_elapsed","level":"w","seconds":0}]}`, "seconds must be an integer > 0"},
		{"seconds-float", `{"thresholds":[{"rule":"total_elapsed","level":"w","seconds":1.5}]}`, "seconds must be an integer > 0"},
		{"statuses", `{"thresholds":[{"rule":"current_stage_dwell","level":"w","seconds":1,"statuses":["ready"]}]}`, "statuses must contain valid run statuses"},
		{"statuses-list", `{"thresholds":[{"rule":"current_stage_dwell","level":"w","seconds":1,"statuses":"engineering"}]}`, "statuses must contain valid run statuses"},
		{"statuses-rule", `{"thresholds":[{"rule":"total_elapsed","level":"w","seconds":1,"statuses":["engineering"]}]}`, "statuses is only valid for current_stage_dwell"},
		{"duplicate", `{"thresholds":[{"rule":"total_elapsed","level":"w","seconds":1},{"rule":"total_elapsed","level":" w ","seconds":2}]}`, "duplicate workflow monitor threshold"},
	} {
		t.Run("monitor-config-"+tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(p, []byte(`{"workflow_monitor":`+tc.raw+`}`), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadWorkflowMonitor(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

func TestMonitorRejectsReservedWebhookKeys(t *testing.T) {
	for _, key := range []string{
		"HERDR_CONFIG_PATH", "SUSHISOUP_HERDR_SESSION", "SUSHISOUP_HERDR_SERVER_MODE",
		"SUSHISOUP_BIN", "SUSHISOUP_SOURCE_CHECKOUT", "PATH", "TMPDIR", "GH_HOST", "GH_CONFIG_DIR",
		"HOME", "SUSHISOUP_ENV_FILE", "SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID",
	} {
		t.Run(key, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.json")
			body := `{"workflow_monitor":{"enabled":false,"slack_webhook_env":" ` + key + ` "}}`
			if err := os.WriteFile(p, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadWorkflowMonitor(p)
			if err == nil || !strings.Contains(err.Error(), "reserved environment variable") {
				t.Fatalf("expected reserved key error, got %v", err)
			}
		})
	}
}

func TestYAMLMonitorIntegerSeconds(t *testing.T) {
	const threshold = `threshold: &threshold
  rule: total_elapsed
  level: warning
workflow_monitor:
  thresholds:
    - <<: *threshold
      seconds: `
	const large = "184467440737095516169876543210"
	path := writeConfig(t, ".yaml", threshold+large)
	monitor, err := LoadWorkflowMonitor(path)
	require.NoError(t, err)
	require.Len(t, monitor.Thresholds, 1)
	require.Equal(t, large, monitor.Thresholds[0].Seconds.String())

	for _, value := range []string{`"10"`, "'10'", "1.5", "1.0", "1e3", "true", "false"} {
		t.Run(value, func(t *testing.T) {
			path := writeConfig(t, ".yml", threshold+value)
			_, err := LoadWorkflowMonitor(path)
			require.ErrorContains(t, err, "seconds must be an integer > 0")
		})
	}
}

func TestYAMLMonitorThresholdsShareStatusLists(t *testing.T) {
	const body = `defaults: &defaults
  rule: current_stage_dwell
  seconds: 10
  statuses: &statuses [reviewing, engineering, reviewing]
workflow_monitor:
  enabled: false
  thresholds:
    - {<<: *defaults, level: warning}
    - {rule: current_stage_dwell, level: critical, seconds: 20, statuses: *statuses}
    - {<<: *defaults, level: notice, statuses: [reviewing, engineering, reviewing]}
    - {<<: *defaults, level: info, statuses: []}
    - {rule: total_elapsed, level: warning, seconds: 10}
`
	path := writeConfig(t, ".yml", body)
	monitor, err := LoadWorkflowMonitorContext(t.Context(), path)
	require.NoError(t, err)
	require.False(t, monitor.Enabled)
	require.Len(t, monitor.Thresholds, 5)
	thresholds := monitor.Thresholds
	for _, threshold := range thresholds[:3] {
		require.Equal(t, []string{"reviewing", "engineering", "reviewing"}, threshold.Statuses)
	}
	require.Same(t, &thresholds[0].Statuses[0], &thresholds[1].Statuses[0])
	require.NotSame(t, &thresholds[0].Statuses[0], &thresholds[2].Statuses[0])
	require.Equal(t, []string{}, thresholds[3].Statuses)
	require.Equal(t, []string{}, thresholds[4].Statuses)

	invalid := strings.Replace(body, "rule: current_stage_dwell, level: critical", "rule: total_elapsed, level: critical", 1)
	path = writeConfig(t, ".yml", invalid)
	_, err = LoadWorkflowMonitorContext(t.Context(), path)
	require.EqualError(t, err, "workflow_monitor.thresholds[1].statuses is only valid for current_stage_dwell")
}

func TestYAMLMonitorCancellationDuringStatusListProcessing(t *testing.T) {
	path := writeConfig(t, ".yml", `statuses: &statuses [engineering, reviewing, fixing, reviewing, fixing, ready_to_merge]
workflow_monitor:
  enabled: false
  thresholds:
    - {rule: current_stage_dwell, level: warning, seconds: 10, statuses: *statuses}
`)
	var decodeChecks int
	_, err := loadData(configCheckContext{t.Context(), func() { decodeChecks++ }}, path)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Let YAML decoding, threshold validation, and two statuses proceed.
	remaining := decodeChecks + 4
	monitor, err := LoadWorkflowMonitorContext(configCheckContext{ctx, func() {
		if remaining == 0 {
			cancel()
		}
		remaining--
	}}, path)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, monitor.Thresholds)
}
