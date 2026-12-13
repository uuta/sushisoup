package config

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/uuta/sushisoup/internal/runtimeenv"
)

var MonitorRules = []string{"total_elapsed", "current_stage_dwell", "cumulative_blocked", "generation_elapsed", "initial_to_ready_to_merge"}

type MonitorThreshold struct {
	Rule, Level string
	// Python accepts arbitrarily large positive integers. Keep their decimal
	// representation for validation/comparison rather than imposing an int64 cap.
	Seconds json.Number
	// YAML aliases can share a status list across thresholds. Treat it as read-only.
	Statuses []string
}
type WorkflowMonitor struct {
	Enabled         bool
	SlackWebhookEnv string
	Thresholds      []MonitorThreshold
}

func LoadWorkflowMonitor(path string, environment ...[]string) (WorkflowMonitor, error) {
	return LoadWorkflowMonitorContext(context.Background(), path, environment...)
}

func LoadWorkflowMonitorContext(ctx context.Context, path string, environment ...[]string) (WorkflowMonitor, error) {
	c := WorkflowMonitor{SlackWebhookEnv: "SUSHISOUP_SLACK_WEBHOOK_URL"}
	root, err := loadData(ctx, path, environment...)
	if err != nil {
		return c, err
	}
	data, _ := root.(map[string]any)
	raw := data["workflow_monitor"]
	if raw == nil {
		return c, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return c, fmt.Errorf("workflow_monitor must be a mapping")
	}
	if v, exists := m["enabled"]; exists {
		if c.Enabled, ok = v.(bool); !ok {
			return c, fmt.Errorf("workflow_monitor.enabled must be a boolean")
		}
	}
	if v, exists := m["slack_webhook_env"]; exists {
		if c.SlackWebhookEnv, ok = v.(string); !ok {
			return c, fmt.Errorf("workflow_monitor.slack_webhook_env must be an environment variable name")
		}
	}
	c.SlackWebhookEnv = strings.TrimSpace(c.SlackWebhookEnv)
	if !regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`).MatchString(c.SlackWebhookEnv) {
		return c, fmt.Errorf("workflow_monitor.slack_webhook_env must be an environment variable name")
	}
	if reservedWebhookKey(c.SlackWebhookEnv) {
		return c, fmt.Errorf("workflow_monitor.slack_webhook_env must not name a reserved environment variable")
	}
	items := []any{}
	if v, exists := m["thresholds"]; exists {
		if items, ok = v.([]any); !ok {
			return c, fmt.Errorf("workflow_monitor.thresholds must be a list")
		}
	}
	identities := map[[2]string]bool{}
	allowed := []string{"claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"}
	statusLists := newConfigStringLists(ctx, isYAMLExtension(filepath.Ext(path)))
	for i, v := range items {
		if err := statusLists.ctx.Err(); err != nil {
			return c, err
		}
		where := fmt.Sprintf("workflow_monitor.thresholds[%d]", i)
		item, ok := v.(map[string]any)
		if !ok {
			return c, fmt.Errorf("%s must be a mapping", where)
		}
		rule, ok := item["rule"].(string)
		if !ok || !slices.Contains(MonitorRules, rule) {
			return c, fmt.Errorf("%s.rule must be one of %s", where, strings.Join(MonitorRules, ", "))
		}
		level, ok := item["level"].(string)
		if !ok || strings.TrimSpace(level) == "" {
			return c, fmt.Errorf("%s.level must be a non-empty string", where)
		}
		seconds, ok := item["seconds"].(json.Number)
		integer, valid := new(big.Int).SetString(string(seconds), 10)
		if !ok || !valid || integer.Sign() <= 0 {
			return c, fmt.Errorf("%s.seconds must be an integer > 0", where)
		}
		statuses := []string{}
		if raw, exists := item["statuses"]; exists {
			values, ok := raw.([]any)
			if !ok {
				return c, fmt.Errorf("%s.statuses must contain valid run statuses", where)
			}
			statuses, err = statusLists.convert(values, func(_ int, v any) (string, error) {
				status, ok := v.(string)
				if !ok || !slices.Contains(allowed, status) {
					return "", fmt.Errorf("%s.statuses must contain valid run statuses", where)
				}
				return status, nil
			})
			if err != nil {
				return c, err
			}
		}
		if len(statuses) > 0 && rule != "current_stage_dwell" {
			return c, fmt.Errorf("%s.statuses is only valid for current_stage_dwell", where)
		}
		level = strings.TrimSpace(level)
		identity := [2]string{rule, level}
		if identities[identity] {
			return c, fmt.Errorf("duplicate workflow monitor threshold %q", identity)
		}
		identities[identity] = true
		c.Thresholds = append(c.Thresholds, MonitorThreshold{rule, level, seconds, statuses})
	}
	if c.Enabled && len(c.Thresholds) == 0 {
		return c, fmt.Errorf("enabled workflow_monitor requires at least one threshold")
	}
	return c, nil
}

func reservedWebhookKey(key string) bool {
	switch key {
	case "HOME", runtimeenv.FileKey, "SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID":
		return true
	default:
		return runtimeenv.IsChildFileKey(key)
	}
}
