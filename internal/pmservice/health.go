package pmservice

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type healthState struct {
	ConsecutiveFailures int    `json:"consecutive_failures"`
	FirstFailureAt      string `json:"first_failure_at"`
	LastError           string `json:"last_error"`
	Alerted             bool   `json:"alerted"`
	RecoveryPending     bool   `json:"recovery_pending"`
}

func updateHealth(path string, code int, lastError string, d Dependencies, errout io.Writer) {
	var state healthState
	warned := false
	warn := func() {
		if !warned {
			fmt.Fprintln(errout, "WARN: pm-step-service health update failed")
			warned = true
		}
	}
	raw, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		warn()
	}
	if json.Unmarshal(raw, &state) != nil {
		state = healthState{}
	}
	before := state
	post := func(message string) bool {
		if d.Lookup == nil {
			return false
		}
		webhook, _ := d.Lookup("SUSHISOUP_SLACK_WEBHOOK_URL")
		if webhook == "" {
			return false
		}
		if err := d.Slack.Post(webhook, message); err != nil {
			warn()
			return false
		}
		return true
	}
	if code != 0 {
		state.ConsecutiveFailures++
		if state.FirstFailureAt == "" {
			state.FirstFailureAt = d.Now().UTC().Format(time.RFC3339)
		}
		state.LastError = lastError
		if state.ConsecutiveFailures >= 3 && !state.Alerted {
			if post(fmt.Sprintf("sushisoup pm-step-service [warning]\nfailed runs: %d\nsince: %s\nlast error: %s", state.ConsecutiveFailures, state.FirstFailureAt, state.LastError)) {
				state.Alerted = true
			}
		}
	} else if state.Alerted || state.RecoveryPending {
		if post(fmt.Sprintf("sushisoup pm-step-service [recovered]\nfailed runs: %d", state.ConsecutiveFailures)) {
			state = healthState{}
		} else {
			state.RecoveryPending = true
		}
	} else {
		state = healthState{}
	}
	if state == before {
		return
	}
	if err := writeHealth(path, state); err != nil {
		warn()
	}
}

func writeHealth(path string, state healthState) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".pm-health-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(raw); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
