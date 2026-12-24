package pmprotocol

import (
	"regexp"
	"slices"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// ChallengerPolicy reads only the persisted triple. Historical or invalid
// input takes the ordinary planning path.
func ChallengerPolicy(input *pyjson.Object, primary []string) []string {
	values, ok := input.Get("challenger_policy").([]any)
	if !ok || len(values) != 3 {
		return nil
	}
	policy := make([]string, 3)
	for i, value := range values {
		policy[i], ok = value.(string)
		if !ok || policy[i] == "" || pytext.Strip(policy[i]) != policy[i] {
			return nil
		}
	}
	if !slices.Contains([]string{"codex", "claude", "opencode", "agy", "sakana"}, policy[0]) ||
		(policy[0] == primary[0] && policy[1] == primary[1]) {
		return nil
	}
	return policy
}

func ValidatePlanningCandidate(value any) error {
	candidate := Object(value)
	valid := func(o *pyjson.Object, key string) bool { return pytext.Strip(Text(o, key)) != "" }
	action := Text(candidate, "action")
	reason, hasReason := candidate.Lookup("human_attention_reason")
	if len(candidate.Fields) != 7 || !valid(candidate, "summary") || !valid(candidate, "minimal_approach") ||
		!slices.Contains(Actions["planning"], action) || !hasReason ||
		(action == "human_attention" && !valid(candidate, "human_attention_reason")) ||
		(action == "handoff_engineer" && reason != nil) {
		return planningError("invalid planning candidate fields, action or reason")
	}
	for _, key := range []string{"touched_paths", "unrequested_scope_to_avoid"} {
		items, ok := candidate.Get(key).([]any)
		if !ok {
			return planningError(key + " must be an array of non-empty strings")
		}
		for _, item := range items {
			s, ok := item.(string)
			if !ok || pytext.Strip(s) == "" {
				return planningError(key + " must be an array of non-empty strings")
			}
		}
	}
	rows, ok := candidate.Get("proof_matrix").([]any)
	if !ok || (action == "handoff_engineer" && len(rows) == 0) {
		return planningError("planning candidate requires a proof_matrix array with rows for a handoff")
	}
	for _, value := range rows {
		row := Object(value)
		if len(row.Fields) != 3 || !valid(row, "surface") || !valid(row, "required_behavioral_proof") || !valid(row, "regression_anchor") {
			return planningError("invalid planning candidate proof row")
		}
	}
	return nil
}

func planningError(message string) error {
	return reviewprotocol.NewError(reviewprotocol.ClassValueError, message)
}

// Require a named automated test or an observable runtime action. The
// procedure syntax deliberately excludes free-form source inspection.
var behavioralProcedure = regexp.MustCompile(`^(?:test [A-Za-z_][A-Za-z0-9_./:#-]*|http (?:GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS) /[^[:space:]]+(?: .+)?|ui (?:open|click|type|submit|reload|navigate|select) .+)$`)

func ValidatePlanningSynthesis(value any) (*pyjson.Object, error) {
	result, err := Validate("planning", value, nil)
	if err != nil {
		return nil, err
	}
	if result.Get("title") != nil || result.Get("body") != nil {
		return nil, planningError("planning synthesis requires null title and body")
	}
	if Text(result, "action") == "human_attention" {
		return result, nil
	}
	if result.Get("human_attention_reason") != nil {
		return nil, planningError("planning synthesis handoff requires null human_attention_reason")
	}
	lines := strings.Split(pytext.Strip(Text(result, "instructions")), "\n")
	header := slices.Index(lines, "Proof Matrix:")
	if header < 0 || header == len(lines)-1 {
		return nil, planningError("planning synthesis handoff requires a Proof Matrix with behavioral proof rows")
	}
	for _, line := range lines[header+1:] {
		row := strings.Split(line, "|")
		if len(row) != 5 || !slices.Contains([]string{"- behavioral_test", "- base_vs_worktree"}, strings.TrimSpace(row[0])) {
			return nil, planningError("Proof Matrix row requires a proof type, surface, executable test, assertion and regression anchor")
		}
		for i := 1; i < len(row); i++ {
			row[i] = pytext.Strip(row[i])
			if row[i] == "" {
				return nil, planningError("Proof Matrix fields must be non-empty")
			}
		}
		if !behavioralProcedure.MatchString(row[2]) {
			return nil, planningError("Proof Matrix requires a named test or an HTTP or UI action")
		}
		if strings.TrimSpace(row[0]) == "- base_vs_worktree" {
			base, worktree, found := strings.Cut(row[3], "; worktree: ")
			base, baseLabeled := strings.CutPrefix(base, "base: ")
			if !found || !baseLabeled || pytext.Strip(base) == "" || pytext.Strip(worktree) == "" || pytext.Strip(base) == pytext.Strip(worktree) {
				return nil, planningError("base_vs_worktree requires distinct base and worktree outcomes")
			}
		}
	}
	return result, nil
}
