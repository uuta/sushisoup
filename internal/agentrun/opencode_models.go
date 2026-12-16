package agentrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

const claudeInitialize = `{"type":"control_request","request_id":"r1","request":{"subtype":"initialize"}}`
const sakanaCacheHelp = "log in and run sakana once to populate $HOME/.sakana/models.json"

type modelListFetch func(context.Context, string) ([]byte, error)

func fetchModelList(ctx context.Context, engine, dir string, environment []string) ([]byte, error) {
	var args []string
	switch engine {
	case "codex":
		args = []string{"debug", "models"}
	case "claude":
		args = []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--settings", `{"disableAllHooks":true}`, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--disable-slash-commands"}
	case "opencode":
		args = []string{"api", "GET", "/api/model"}
	case "agy":
		args = []string{"models"}
	case "sakana":
		raw, err := os.ReadFile(pathutil.Join(dir, ".sakana", "models.json"))
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s (model cache is missing)", sakanaCacheHelp)
		}
		return raw, err
	default:
		return nil, fmt.Errorf("unsupported engine %q", engine)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := runtimeenv.Command(ctx, environment, engine, args...)
	cmd.Dir, cmd.WaitDelay = dir, time.Second
	if engine == "claude" {
		cmd.Stdin = strings.NewReader(claudeInitialize + "\n")
	}
	return cmd.Output()
}

// ModelChoice preserves the effort order returned by the CLI, then the catalog.
type ModelChoice struct {
	Model   string
	Efforts []string
}

func validModel(model string) bool {
	return strings.TrimSpace(model) != "" && !strings.Contains(strings.ToLower(model), "astra")
}

// ModelChoices fetches the current CLI list outside a transaction and unions it
// with the already-read catalog from ModelSettings("show").
func ModelChoices(ctx context.Context, engine string, catalog []*store.CatalogModel, fetch modelListFetch, wait func(time.Duration)) ([]ModelChoice, error) {
	if wait == nil {
		wait = func(delay time.Duration) {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
			}
		}
	}
	var choices []ModelChoice
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := fetch(ctx, engine)
		if err != nil {
			return nil, fmt.Errorf("could not retrieve %s model list: %w", engine, err)
		}
		var empty bool
		choices, empty, err = parseModelList(engine, raw)
		if err != nil {
			formatError := "invalid JSON"
			if engine == "agy" {
				formatError = "invalid output"
			}
			return nil, fmt.Errorf("could not retrieve %s model list: %s: %w", engine, formatError, err)
		}
		if !empty {
			break
		}
		if engine == "sakana" {
			return nil, fmt.Errorf("could not retrieve sakana model list: %s (no enabled models in cache)", sakanaCacheHelp)
		}
		if engine != "opencode" || attempt == 2 {
			return nil, fmt.Errorf("could not retrieve %s model list: data is empty", engine)
		}
		wait(time.Second)
	}
	result := []ModelChoice{}
	add := func(model, effort string) {
		if !validModel(model) || strings.TrimSpace(effort) == "" {
			return
		}
		for i := range result {
			if result[i].Model == model {
				if !slices.Contains(result[i].Efforts, effort) {
					result[i].Efforts = append(result[i].Efforts, effort)
				}
				return
			}
		}
		result = append(result, ModelChoice{model, []string{effort}})
	}
	for _, choice := range choices {
		for _, effort := range choice.Efforts {
			add(choice.Model, effort)
		}
	}
	if engine != "sakana" {
		for _, row := range catalog {
			if row.Engine == engine {
				add(row.Model, row.Effort)
			}
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("could not retrieve %s model list: no selectable models", engine)
	}
	return result, nil
}

func parseModelList(engine string, raw []byte) ([]ModelChoice, bool, error) {
	var result []ModelChoice
	switch engine {
	case "agy":
		return parseAgyModelList(raw)
	case "sakana":
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, true, nil
		}
		var response struct {
			Providers []struct {
				Models []struct {
					ID       string
					Disabled bool
				}
			}
		}
		if err := json.Unmarshal(raw, &response); err != nil {
			return nil, false, err
		}
		for _, provider := range response.Providers {
			for _, model := range provider.Models {
				if !model.Disabled && validModel(model.ID) {
					result = append(result, ModelChoice{model.ID, []string{"high", "xhigh"}})
				}
			}
		}
	case "opencode":
		var response struct {
			Data []struct {
				ID         string
				ProviderID string
				Variants   []struct{ ID string }
			}
		}
		if err := json.Unmarshal(raw, &response); err != nil {
			return nil, false, err
		}
		for _, model := range response.Data {
			c := ModelChoice{Model: model.ProviderID + "/" + model.ID}
			for _, effort := range model.Variants {
				c.Efforts = append(c.Efforts, effort.ID)
			}
			result = append(result, c)
		}
		return result, len(response.Data) == 0, nil
	case "codex":
		var response struct {
			Models []struct {
				Slug, Visibility string
				Levels           []struct{ Effort string } `json:"supported_reasoning_levels"`
			}
		}
		if err := json.Unmarshal(raw, &response); err != nil {
			return nil, false, err
		}
		for _, model := range response.Models {
			if model.Visibility != "list" {
				continue
			}
			c := ModelChoice{Model: model.Slug}
			for _, effort := range model.Levels {
				c.Efforts = append(c.Efforts, effort.Effort)
			}
			result = append(result, c)
		}
	case "claude":
		scanner := bufio.NewScanner(bytes.NewReader(raw))
		scanner.Buffer(make([]byte, 4096), 16*1024*1024)
		for scanner.Scan() {
			var envelope struct {
				Type     string
				Response json.RawMessage
			}
			if err := json.Unmarshal(scanner.Bytes(), &envelope); err != nil {
				return nil, false, err
			}
			if envelope.Type != "control_response" {
				continue
			}
			var response struct {
				Subtype  string
				Response struct {
					Models []struct {
						Value   string
						Efforts []string `json:"supportedEffortLevels"`
					}
				}
			}
			if err := json.Unmarshal(envelope.Response, &response); err != nil {
				return nil, false, err
			}
			if response.Subtype != "success" {
				continue
			}
			for _, model := range response.Response.Models {
				if model.Value != "default" {
					result = append(result, ModelChoice{model.Value, model.Efforts})
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return nil, false, err
		}
	default:
		return nil, false, fmt.Errorf("unsupported engine %q", engine)
	}
	return result, len(result) == 0, nil
}

func parseAgyModelList(raw []byte) ([]ModelChoice, bool, error) {
	var choices []ModelChoice
	positions := make(map[string]int)
	lineNumber := 0
	for line := range strings.SplitSeq(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		lineNumber++
		line = strings.Trim(line, " \t")
		if line == "" {
			continue
		}
		if !utf8.ValidString(line) || strings.ContainsFunc(line, func(r rune) bool {
			return r != '\t' && unicode.IsControl(r)
		}) {
			return nil, false, fmt.Errorf("line %d contains invalid UTF-8 or control characters", lineNumber)
		}
		separator := strings.IndexAny(line, " \t")
		if separator < 0 {
			return nil, false, fmt.Errorf("line %d is missing a model display name", lineNumber)
		}
		model, effort := splitAgyModel(line[:separator])
		if model == "" {
			return nil, false, fmt.Errorf("line %d is missing a base model name", lineNumber)
		}
		i, exists := positions[model]
		if !exists {
			i = len(choices)
			positions[model] = i
			choices = append(choices, ModelChoice{Model: model})
		}
		if !slices.Contains(choices[i].Efforts, effort) {
			choices[i].Efforts = append(choices[i].Efforts, effort)
		}
	}
	return choices, len(choices) == 0, nil
}

func splitAgyModel(model string) (string, string) {
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		if base, ok := strings.CutSuffix(model, "-"+effort); ok {
			return base, effort
		}
	}
	return model, "default"
}

func setModel(ctx context.Context, db Store, role, engine, model, effort string, fetch modelListFetch, wait func(time.Duration)) error {
	if role == "engineer" && engine == "sakana" {
		return fmt.Errorf("sakana is unavailable for the engineer role")
	}
	snapshot, err := db.ModelSettings(ctx, "show", nil)
	if err != nil {
		return err
	}
	if base, _ := splitAgyModel(model); engine == "agy" && base != model {
		return fmt.Errorf("agy model %q has an effort suffix; use the base model name with a separate effort", model)
	}
	catalog := snapshot.Catalog
	if engine != "sakana" {
		for _, row := range catalog {
			if row.Engine == engine && row.Model == model && row.Effort == effort {
				_, err = db.ModelSettings(ctx, "set", []string{role, engine, model, effort})
				return err
			}
		}
	}
	choices, err := ModelChoices(ctx, engine, catalog, fetch, wait)
	if err != nil {
		return err
	}
	if !validModel(model) {
		return fmt.Errorf("%s model %q violates catalog constraints: model must be non-empty and must not contain astra", engine, model)
	}
	for _, choice := range choices {
		if choice.Model != model {
			continue
		}
		if !slices.Contains(choice.Efforts, effort) {
			return fmt.Errorf("%s model %q does not support effort %q; available efforts: [%s]", engine, model, effort, strings.Join(choice.Efforts, ", "))
		}
		return db.SetVerifiedModel(ctx, role, engine, model, effort)
	}
	return fmt.Errorf("%s model %q was not found in %s model list", engine, model, engine)
}
