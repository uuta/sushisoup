package slicer

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/uuta/sushisoup/internal/pyjson"
)

type plan struct {
	Slices []sliceContract `json:"slices"`
}

type sliceContract struct {
	Key                  *string            `json:"key,omitempty"`
	Title                string             `json:"title"`
	Goal                 string             `json:"goal"`
	TouchedPaths         []string           `json:"touched_paths"`
	InScope              []string           `json:"in_scope"`
	OutOfScope           []string           `json:"out_of_scope"`
	DoneWhen             []string           `json:"done_when"`
	NotDoneIf            []string           `json:"not_done_if"`
	RequiredVerification []string           `json:"required_verification"`
	BeforeMergeChecks    []beforeMergeCheck `json:"before_merge_checks,omitempty"`
	DependsOn            []json.RawMessage  `json:"depends_on"`
	dependencies         []int
}

type beforeMergeCheck struct {
	Check  string `json:"check"`
	Owner  string `json:"owner"`
	Timing string `json:"timing"`
}

var (
	titlePattern         = regexp.MustCompile(`^\[[^\[\]\s]+\] \S.*$`)
	commandName          = regexp.MustCompile(`^(?:\./)?[a-zA-Z0-9][a-zA-Z0-9_./+-]*$`)
	keyPattern           = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	planningOnly         = regexp.MustCompile(`(?i)^(?:(?:clarify|reconcile|decide|determine|define|agree on|review|discuss)\b.*\b(?:policy|specifications?|requirements?|scope|options?|what to (?:do|build))\b|(?:investigate|research)\b|policy clarification\b|specification (?:reconciliation|investigation)\b)`)
	implementationAction = regexp.MustCompile(`(?i)\b(?:and|then) (?:add|implement|fix|update|remove|ship|build|wire|change|enforce|document)\b`)
	artifactPointer      = regexp.MustCompile(`(?i)(?:^|[[:space:][:punct:]])tmp/`)
	ciOnly               = regexp.MustCompile(`(?i)\b(?:ci[- ]only|(?:github actions|pipeline|ci|checks?)\s+(?:is |are |turns? )?(?:green|passes?|passing|succeeds?|successful)|gh (?:run|workflow|pr checks)\b|wait for (?:ci|github actions)|(?:in|on|via) (?:ci|github actions)\b)`)
)

func validPath(path string) bool {
	return path != "." && fs.ValidPath(path) && path == strings.TrimSpace(path) &&
		!strings.ContainsAny(path, "\\:`") && !strings.ContainsFunc(path, unicode.IsControl) &&
		!slices.ContainsFunc(strings.Split(path, "/"), func(part string) bool { return strings.EqualFold(part, ".git") })
}

func contractText(s string) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	})
}

func concreteVerification(check string) bool {
	if artifactPointer.MatchString(check) || ciOnly.MatchString(check) {
		return false
	}
	check = strings.TrimSpace(check)
	explicit := len(check) >= 4 && strings.EqualFold(check[:4], "run ")
	if explicit {
		check = strings.TrimSpace(check[4:])
	}
	explicit = explicit || strings.HasPrefix(check, "`")
	words := strings.Fields(strings.Trim(check, "` "))
	if len(words) == 0 {
		return false
	}
	switch strings.ToLower(words[0]) {
	case "check", "verify", "inspect", "confirm", "compare", "open", "assert":
		return len(words) >= 4
	case "pytest", "make":
		return true
	case "go", "git", "rtk", "npm", "pnpm", "bun", "yarn", "cargo", "uv", "python", "python3", "node", "bash", "sh",
		"swift", "xcodebuild", "gradle", "mvn", "dotnet", "docker", "curl", "mise", "just", "test", "sushisoup":
		return len(words) > 1
	case "run", "ensure", "see", "all", "tests", "ci", "github", "manual", "n/a", "none", "todo", "tbd", "pass", "success":
		return false
	default:
		// An explicit command or a relative executable can be repo-specific.
		return commandName.MatchString(words[0]) && (explicit || strings.HasPrefix(words[0], "./") ||
			(len(words) > 1 && strings.HasPrefix(words[1], "-")))
	}
}

func (s sliceContract) validate() error {
	if !titlePattern.MatchString(s.Title) || !contractText(s.Title) || strings.ContainsAny(s.Title, "\n\t") {
		return fmt.Errorf("title must have the form [scope] summary on one line")
	}
	if !contractText(s.Goal) {
		return fmt.Errorf("goal must be non-empty text")
	}
	_, summary, _ := strings.Cut(s.Title, "] ")
	for _, value := range []string{summary, s.Goal} {
		if planningOnly.MatchString(strings.TrimSpace(value)) && !implementationAction.MatchString(value) {
			return fmt.Errorf("policy and specification investigation require an implementation goal")
		}
	}
	for _, section := range []struct {
		name  string
		items []string
	}{
		{"touched_paths", s.TouchedPaths},
		{"in_scope", s.InScope},
		{"out_of_scope", s.OutOfScope},
		{"done_when", s.DoneWhen},
		{"not_done_if", s.NotDoneIf},
		{"required_verification", s.RequiredVerification},
	} {
		if len(section.items) == 0 ||
			slices.ContainsFunc(section.items, func(value string) bool { return !contractText(value) }) {
			return fmt.Errorf("%s must contain non-empty text items", section.name)
		}
	}
	for _, path := range s.TouchedPaths {
		if !validPath(path) {
			return fmt.Errorf("invalid touched path %q", path)
		}
	}
	for _, check := range s.RequiredVerification {
		if !concreteVerification(check) {
			return fmt.Errorf("required_verification needs a concrete worktree command or check, got %q", check)
		}
	}
	for _, check := range s.BeforeMergeChecks {
		if !contractText(check.Check) || !contractText(check.Owner) || !contractText(check.Timing) {
			return fmt.Errorf("each before_merge_checks item needs check, owner and timing")
		}
	}
	if s.DependsOn == nil {
		return fmt.Errorf("depends_on must be an array")
	}
	return nil
}

func validatePlan(value any, maximum int) (plan, error) {
	root, ok := value.(*pyjson.Object)
	if !ok {
		return plan{}, fmt.Errorf("invalid slice plan schema: expected a JSON object")
	}
	raw, err := pyjson.Encode(root, pyjson.Unicode)
	if err != nil {
		return plan{}, err
	}
	var result plan
	if err := jsonv2.Unmarshal(raw, &result, jsonv2.RejectUnknownMembers(true)); err != nil {
		return plan{}, fmt.Errorf("invalid slice plan schema: %w", err)
	}
	maximum = min(maximum, 5)
	if n := len(result.Slices); n < 1 || n > maximum {
		return plan{}, fmt.Errorf("expected 1–%d slices, got %d", maximum, n)
	}
	items := root.Get("slices").([]any)
	keys := make(map[string]int)
	for i, s := range result.Slices {
		if item, ok := items[i].(*pyjson.Object); ok {
			if checks, set := item.Lookup("before_merge_checks"); set && checks == nil {
				return plan{}, fmt.Errorf("slice %d: before_merge_checks must be an array", i)
			}
		}
		if err := s.validate(); err != nil {
			return plan{}, fmt.Errorf("slice %d: %w", i, err)
		}
		if s.Key == nil {
			continue
		}
		key := *s.Key
		if _, exists := keys[key]; exists || !keyPattern.MatchString(key) {
			return plan{}, fmt.Errorf("slice %d has invalid or duplicate key %q", i, key)
		}
		keys[key] = i
	}
	return orderPlan(result, keys)
}

func orderPlan(input plan, keys map[string]int) (plan, error) {
	n := len(input.Slices)
	deps := make([][]int, n)
	reachable := make([][]bool, n)
	for i, s := range input.Slices {
		reachable[i] = make([]bool, n)
		for _, ref := range s.DependsOn {
			dep, err := dependencyIndex(ref, keys)
			if err != nil || dep < 0 || dep >= n || dep == i || reachable[i][dep] {
				return plan{}, fmt.Errorf("slice %d has invalid dependency %s", i, ref)
			}
			deps[i] = append(deps[i], dep)
			reachable[i][dep] = true
		}
	}
	for via := range n {
		for from := range n {
			for to := range n {
				reachable[from][to] = reachable[from][to] || reachable[from][via] && reachable[via][to]
			}
		}
	}
	for i, seen := range reachable {
		if seen[i] {
			return plan{}, fmt.Errorf("dependency cycle involving slice %d", i)
		}
		for j := range i {
			if !seen[j] && !reachable[j][i] && overlaps(input.Slices[i], input.Slices[j]) {
				return plan{}, fmt.Errorf("slices %d and %d have overlapping touched_paths without dependency ordering", j, i)
			}
		}
	}

	var ordered plan
	index := make(map[int]int)
	var visit func(int)
	visit = func(i int) {
		if _, done := index[i]; done {
			return
		}
		s := input.Slices[i]
		s.DependsOn = make([]json.RawMessage, 0, len(deps[i]))
		for _, dep := range deps[i] {
			visit(dep)
			s.dependencies = append(s.dependencies, index[dep])
			s.DependsOn = append(s.DependsOn, json.RawMessage(strconv.Itoa(index[dep])))
		}
		index[i] = len(ordered.Slices)
		ordered.Slices = append(ordered.Slices, s)
	}
	for i := range n {
		visit(i)
	}
	return ordered, nil
}

func dependencyIndex(raw json.RawMessage, keys map[string]int) (int, error) {
	if raw[0] == '"' {
		var key string
		if err := json.Unmarshal(raw, &key); err != nil {
			return -1, err
		}
		if i, found := keys[key]; found {
			return i, nil
		}
		return -1, fmt.Errorf("unknown slice key")
	}
	return strconv.Atoi(string(raw))
}

func overlaps(a, b sliceContract) bool {
	for _, left := range a.TouchedPaths {
		for _, right := range b.TouchedPaths {
			if left == right || strings.HasPrefix(left, right+"/") || strings.HasPrefix(right, left+"/") {
				return true
			}
		}
	}
	return false
}
