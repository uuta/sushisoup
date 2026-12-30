// Package config loads and validates repository and monitor configuration.
package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
)

func truth(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		n, _ := x.Float64()
		return n != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// Inspect the open file rather than its path. O_NONBLOCK lets us reject a FIFO
// even when a replacement races config discovery.
func readConfig(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("config must be a regular file: %s", path)
	}
	return io.ReadAll(file)
}

func isYAMLExtension(ext string) bool {
	return strings.EqualFold(ext, ".yaml") || strings.EqualFold(ext, ".yml")
}

func loadData(ctx context.Context, path string, _ ...[]string) (any, error) {
	ext := filepath.Ext(path)
	isYAML := isYAMLExtension(ext)
	if isYAML {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	raw, err := readConfig(path)
	if err != nil {
		return nil, err
	}
	switch {
	case isYAML:
		root, err := decodeYAMLConfig(ctx, raw)
		if err != nil {
			return nil, fmt.Errorf("invalid YAML config: %s: %w", path, err)
		}
		return root, nil
	case strings.ToLower(ext) != ".json":
		return nil, fmt.Errorf("Unsupported config extension: %s", ext)
	}
	var root any
	if !json.Valid(raw) {
		return nil, fmt.Errorf("invalid JSON config: %s", path)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, err
	}
	return root, nil
}

func decodeYAMLConfig(ctx context.Context, raw []byte) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(bytes.Trim(raw, " \t\r\n")) == 0 {
		return map[string]any{}, ctx.Err()
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil && err != io.EOF {
		return nil, err
	}
	if len(document.Content) == 0 {
		return map[string]any{}, ctx.Err()
	}
	var extra yaml.Node
	switch err := decoder.Decode(&extra); err {
	case nil:
		return nil, fmt.Errorf("multiple YAML documents")
	case io.EOF:
	default:
		return nil, err
	}
	root, err := yamlConfigValue(ctx, document.Content[0], make(map[*yaml.Node]*any))
	if err != nil {
		return nil, err
	}
	if root == nil {
		root = map[string]any{}
	}
	return root, ctx.Err()
}

const yamlQuotedStyle = yaml.SingleQuotedStyle | yaml.DoubleQuotedStyle | yaml.LiteralStyle | yaml.FoldedStyle

var decimalYAMLInteger = regexp.MustCompile(`^-?[0-9]+$`)

func yamlConfigValue(ctx context.Context, node *yaml.Node, aliases map[*yaml.Node]*any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Anchor == "" {
		return yamlConfigNode(ctx, node, aliases)
	}
	// Cache the anchored node itself so direct references and aliases share its value.
	if cached, ok := aliases[node]; ok {
		if cached == nil {
			return nil, fmt.Errorf("line %d: recursive alias %q", node.Line, node.Anchor)
		}
		return *cached, nil
	}
	aliases[node] = nil
	value, err := yamlConfigNode(ctx, node, aliases)
	if err != nil {
		return nil, err
	}
	aliases[node] = &value
	return value, nil
}

func yamlConfigNode(ctx context.Context, node *yaml.Node, aliases map[*yaml.Node]*any) (any, error) {
	switch node.Kind {
	case yaml.MappingNode:
		values := make(map[string]any)
		var merges []*yaml.Node
		for i := 0; i < len(node.Content); i += 2 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			key, child := node.Content[i], node.Content[i+1]
			if key.Kind == yaml.ScalarNode && key.ShortTag() == "!!merge" {
				merges = append(merges, child)
				continue
			}
			if key.Kind == yaml.AliasNode {
				key = key.Alias
			}
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || plainYAMLInteger(key) {
				return nil, fmt.Errorf("line %d: mapping key must be a string", key.Line)
			}
			value, err := yamlConfigValue(ctx, child, aliases)
			if err != nil {
				return nil, err
			}
			values[key.Value] = value
		}
		// Explicit keys win over merges, and earlier merge sources win over later ones.
		for _, merge := range merges {
			value, err := yamlConfigValue(ctx, merge, aliases)
			if err != nil {
				return nil, err
			}
			sources, ok := value.([]any)
			if !ok {
				sources = []any{value}
			}
			for _, source := range sources {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				mapping, ok := source.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("line %d: merge source must be a mapping", merge.Line)
				}
				for name, value := range mapping {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if _, exists := values[name]; !exists {
						values[name] = value
					}
				}
			}
		}
		return values, nil
	case yaml.SequenceNode:
		values := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := yamlConfigValue(ctx, child, aliases)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		return values, nil
	case yaml.ScalarNode:
		return yamlConfigScalar(node)
	default:
		return nil, fmt.Errorf("line %d: unexpected YAML node kind %d", node.Line, node.Kind)
	}
}

// The resolver may tag integers outside uint64 as floats.
func plainYAMLInteger(node *yaml.Node) bool {
	tag := node.ShortTag()
	return node.Style&yamlQuotedStyle == 0 &&
		(node.Style&yaml.TaggedStyle == 0 || tag == "!!int") &&
		decimalYAMLInteger.MatchString(node.Value)
}

func yamlConfigScalar(node *yaml.Node) (any, error) {
	if plainYAMLInteger(node) {
		return json.Number(node.Value), nil
	}
	if node.Style&yamlQuotedStyle != 0 && decimalYAMLInteger.MatchString(node.Value) {
		return node.Value, nil
	}
	tag := node.ShortTag()
	switch tag {
	case "!!null", "!!bool", "!!int", "!!float":
		var value any
		if err := node.Decode(&value); err != nil {
			return nil, err
		}
		switch scalar := value.(type) {
		case int, int64, uint64:
			return json.Number(fmt.Sprint(value)), nil
		case float64:
			if math.IsNaN(scalar) || math.IsInf(scalar, 0) {
				return nil, fmt.Errorf("line %d: non-finite YAML number %q", node.Line, node.Value)
			}
		}
		return value, nil
	default:
		return node.Value, nil
	}
}

type configStringLists struct {
	ctx    context.Context
	shared map[*any][]string
}

func newConfigStringLists(ctx context.Context, isYAML bool) configStringLists {
	if isYAML {
		return configStringLists{ctx: ctx, shared: make(map[*any][]string)}
	}
	return configStringLists{ctx: context.Background()}
}

func (lists configStringLists) convert(values []any, convertItem func(int, any) (string, error)) ([]string, error) {
	if err := lists.ctx.Err(); err != nil {
		return nil, err
	}
	var key *any
	if lists.shared != nil && len(values) != 0 {
		// The YAML decoder shares complete slices. Their first slot identifies the list.
		key = &values[0]
	}
	if cached, ok := lists.shared[key]; ok {
		return cached, nil
	}
	converted := make([]string, len(values))
	for i, value := range values {
		if err := lists.ctx.Err(); err != nil {
			return nil, err
		}
		item, err := convertItem(i, value)
		if err != nil {
			return nil, err
		}
		converted[i] = item
	}
	if err := lists.ctx.Err(); err != nil {
		return nil, err
	}
	if key != nil {
		lists.shared[key] = converted
	}
	return converted, nil
}

type Repository struct {
	FullName, WorkspaceRoot, DefaultBranch, MainCheckoutPath string
	Enabled                                                  bool
	// YAML aliases can share a reviewer list across repositories. Treat it as read-only.
	RequiredReviewers                                               []string
	ReviewImportanceThreshold, CIFixMaxAttempts, CIRetryMaxAttempts int
	PRReviewFixMaxRounds                                            int
}

func (r Repository) ShortName() string {
	_, short, ok := strings.Cut(r.FullName, "/")
	if ok {
		return short
	}
	return r.FullName
}
func (r Repository) MainCheckout() string {
	if r.MainCheckoutPath != "" {
		return r.MainCheckoutPath
	}
	return strings.TrimRight(r.WorkspaceRoot, "/") + "/" + r.DefaultBranch
}
func (r Repository) Worktree(issue int) string {
	return r.RunWorktree(fmt.Sprint(issue))
}
func (r Repository) RunWorktree(basename string) string {
	return strings.TrimRight(r.WorkspaceRoot, "/") + "/.worktrees/" + basename
}
func Load(path string, environment ...[]string) ([]string, error) {
	return LoadContext(context.Background(), path, environment...)
}

func LoadContext(ctx context.Context, path string, environment ...[]string) ([]string, error) {
	repos, e := LoadRepositoriesContext(ctx, path, environment...)
	if e != nil {
		return nil, e
	}
	out := []string{}
	for _, r := range repos {
		if r.Enabled {
			out = append(out, r.FullName)
		}
	}
	return out, nil
}
func LoadRepositories(path string, environment ...[]string) ([]Repository, error) {
	return LoadRepositoriesContext(context.Background(), path, environment...)
}

func LoadRepositoriesContext(ctx context.Context, path string, environment ...[]string) ([]Repository, error) {
	root, e := loadData(ctx, path, environment...)
	if e != nil {
		return nil, e
	}
	data, _ := root.(map[string]any)
	rows, ok := data["repositories"].([]any)
	if !ok {
		return nil, fmt.Errorf("Config missing 'repositories' list: %s", path)
	}
	isYAML := isYAMLExtension(filepath.Ext(path))
	reviewerLists := newConfigStringLists(ctx, isYAML)
	out := []Repository{}
	for i, item := range rows {
		if isYAML {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		r, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("repositories[%d] must be a mapping", i)
		}
		for _, field := range []string{"full_name", "workspace_root", "default_branch"} {
			value, exists := r[field]
			if !exists {
				return nil, fmt.Errorf("repositories[%d] missing required field: %s", i, field)
			}
			if isYAML {
				// Formatting a collection would walk each reference to shared aliases.
				switch value.(type) {
				case []any, map[string]any:
					return nil, fmt.Errorf("repositories[%d].%s must be a scalar", i, field)
				}
			}
		}
		reviewers, err := loadRequiredReviewers(reviewerLists, r["required_reviewers"], i)
		if err != nil {
			return nil, err
		}
		if v := r["main_checkout_path"]; v != nil {
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("repositories[%d].main_checkout_path must be a non-empty string", i)
			}
			if !filepath.IsAbs(strings.TrimSpace(s)) {
				return nil, fmt.Errorf("repositories[%d].main_checkout_path must be an absolute path, got '%s'", i, strings.TrimSpace(s))
			}
		}
		for _, f := range []string{"review_importance_threshold", "ci_fix_max_attempts", "ci_retry_max_attempts", "pr_review_fix_max_rounds"} {
			if v := r[f]; v != nil {
				n, ok := v.(json.Number)
				min := 0
				bound := "0"
				if f == "review_importance_threshold" {
					min = 1
					bound = "1"
				}
				if !ok || strings.ContainsAny(string(n), ".eE") || strings.HasPrefix(string(n), "-") || (min == 1 && strings.TrimLeft(string(n), "0") == "") {
					return nil, fmt.Errorf("repositories[%d].%s must be an integer >= %s, got %s", i, f, bound, repr(v))
				}
			}
		}
		if b, ok := r["review_backend"]; ok {
			if b == "tmux" {
				return nil, fmt.Errorf("review_backend='tmux' is retired for sushisoup reviewers; remove the setting or use review_backend='noninteractive'")
			}
			if b != "noninteractive" {
				return nil, fmt.Errorf("review_backend must be 'noninteractive'")
			}
		}
		enabled, exists := r["enabled"]
		entry := Repository{FullName: pyString(r["full_name"]), WorkspaceRoot: pyString(r["workspace_root"]), DefaultBranch: pyString(r["default_branch"]), Enabled: !exists || truth(enabled), RequiredReviewers: reviewers}
		if path, ok := r["main_checkout_path"].(string); ok {
			entry.MainCheckoutPath = strings.TrimSpace(path)
		}
		retainWatcherSettings(&entry, r)
		out = append(out, entry)
	}
	return out, nil
}
func repr(v any) string {
	switch x := v.(type) {
	case string:
		return "'" + x + "'"
	case []any:
		return "a sequence"
	case map[string]any:
		return "a mapping"
	default:
		return pyString(v)
	}
}
func pyString(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(v)
	}
}

func LoadMaxActiveRuns(path string, environment ...[]string) (int, error) {
	return LoadMaxActiveRunsContext(context.Background(), path, environment...)
}

func LoadMaxActiveRunsContext(ctx context.Context, path string, environment ...[]string) (int, error) {
	root, e := loadData(ctx, path, environment...)
	if e != nil {
		return 0, e
	}
	data, _ := root.(map[string]any)
	v, ok := data["max_active_runs"]
	if !ok {
		return 1, nil
	}
	n, isNum := v.(json.Number)
	i, parseErr := n.Int64()
	if !isNum || parseErr != nil || i < 1 {
		return 0, fmt.Errorf("max_active_runs must be an integer >= 1, got %s in %s", repr(v), path)
	}
	return int(i), nil
}
