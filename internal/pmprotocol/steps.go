// Package pmprotocol owns the finite PM schema, prompts and result validation.
package pmprotocol

import (
	"embed"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/redact"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

//go:embed assets/*
var assets embed.FS
var Actions = map[string][]string{"planning": {"handoff_engineer", "human_attention"}, "review_selection": {"human_attention", "select_review"}, "triage": {"fix", "human_attention", "prepare_pr"}, "fix_handoff": {"handoff_engineer", "human_attention"}, "pr_preparation": {"human_attention", "open_pr"}}

func Object(v any) *pyjson.Object {
	if o, ok := v.(*pyjson.Object); ok && o != nil {
		return o
	}
	return pyjson.O()
}
func Text(o *pyjson.Object, k string) string { s, _ := o.Get(k).(string); return s }
func Validate(kind string, value any, input *pyjson.Object) (*pyjson.Object, error) {
	if kind == PlanningCandidate {
		return validatePlanningCandidate(value)
	}
	synthesis := kind == PlanningSynthesis
	if synthesis {
		kind = "planning"
	}
	actions, ok := Actions[kind]
	if !ok {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("unsupported PM step kind %s", pyjson.Repr(kind)))
	}
	result, ok := value.(*pyjson.Object)
	if !ok || result == nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "PM step result must be a JSON object")
	}
	fields := []string{"action", "summary", "instructions", "title", "body", "human_attention_reason"}
	if kind == "review_selection" {
		fields = []string{"action", "summary", "workflow_identifier", "workflow_version", "configuration", "human_attention_reason"}
	}
	keys := result.Keys()
	sort.Strings(keys)
	sort.Strings(fields)
	if !slices.Equal(keys, fields) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "PM step result fields must be exactly: "+strings.Join(fields, ", "))
	}
	action := Text(result, "action")
	if !slices.Contains(actions, action) {
		if kind == "pr_preparation" {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "PR preparation action must be open_pr or human_attention")
		}
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("invalid %s action %s", kind, pyjson.Repr(result.Get("action"))))
	}
	nonempty := func(key string) bool { s, ok := result.Get(key).(string); return ok && pytext.Strip(s) != "" }
	if !nonempty("summary") {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "PM step result requires a non-empty summary")
	}
	if action == "human_attention" && !nonempty("human_attention_reason") {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "human_attention requires a specific non-empty reason")
	}
	if action == "handoff_engineer" && result.Get("instructions") != nil {
		if _, ok := result.Get("instructions").(string); !ok {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "engineer handoff instructions must be a string or null")
		}
	}
	if action == "open_pr" {
		for _, key := range []string{"title", "body"} {
			if !nonempty(key) {
				return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "open_pr requires non-empty "+key)
			}
		}
	}
	if synthesis {
		if result.Get("title") != nil || result.Get("body") != nil {
			return nil, planningError("planning synthesis requires null title and body")
		}
		if action == "handoff_engineer" {
			if err := validateProofMatrix(Text(result, "instructions")); err != nil {
				return nil, err
			}
		}
	}
	result = result.Copy()
	if kind == "pr_preparation" && action == "open_pr" {
		body, err := normalizePRBody(Text(result, "body"), input)
		if err != nil {
			return nil, err
		}
		result.Set("body", body)
		result.Set("title", redact.Credentials(Text(result, "title")))
	}
	if action == "select_review" {
		if result.Get("workflow_identifier") != "noninteractive" {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "unsupported review workflow "+pyjson.Repr(result.Get("workflow_identifier")))
		}
		config := Object(result.Get("configuration"))
		_, object := result.Get("configuration").(*pyjson.Object)
		valid := object && pyjson.Equal(config, pyjson.O())
		if profiles := input.Get("profile_options"); profiles != nil {
			valid = object && len(config.Fields) == 1 && config.Fields[0].Key == "profile" && contains(profiles, config.Get("profile"))
		}
		if result.Get("workflow_version") != "v1" || !valid {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "review workflow version/configuration is not allowlisted")
		}
	}
	if kind == "triage" && input != nil {
		expected := map[string]string{"clean": "prepare_pr", "residual": "prepare_pr", "fix_required": "fix", "blocked": "human_attention"}[Text(input, "review_status")]
		if expected == "" || action != expected || !validResidualTriage(input) {
			var want any = expected
			if expected == "" {
				want = nil
			}
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("triage action must preserve the DB-authoritative review result: expected %s, got %s", pyjson.Repr(want), pyjson.Repr(action)))
		}
	}
	return result, nil
}
func contains(values, v any) bool {
	switch values := values.(type) {
	case []any:
		for _, item := range values {
			if pyjson.Equal(item, v) {
				return true
			}
		}
	case *pyjson.Object:
		if key, ok := v.(string); ok {
			_, found := values.Lookup(key)
			return found
		}
	}
	return false
}

type ResidualIssueLink struct {
	Number int
	Title  string
}

var closingReference = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)[[:space:]]*:?[[:space:]]*(\[?(?:[a-z0-9_.-]+/[a-z0-9_.-]+)?#[0-9]+|<?https://github\.com/[a-z0-9_.-]+/[a-z0-9_.-]+/issues/[0-9]+)`)

func NonClosingReferences(text string) string {
	return closingReference.ReplaceAllString(text, "References ${1}")
}

func ClosesIssue(text, repository string, issue int) bool {
	for _, match := range closingReference.FindAllStringSubmatch(text, -1) {
		ref := strings.TrimLeft(match[1], "[<")
		repo, number, ok := strings.Cut(ref, "#")
		if !ok {
			ref = strings.ToLower(ref[len("https://github.com/"):])
			i := strings.LastIndex(ref, "/issues/")
			repo, number = ref[:i], ref[i+len("/issues/"):]
		}
		n, err := strconv.Atoi(number)
		if err == nil && n == issue && (repo == "" || strings.EqualFold(repo, repository)) {
			return true
		}
	}
	return false
}

func ResidualIssueSection(links []ResidualIssueLink) string {
	if len(links) == 0 {
		return ""
	}
	var section strings.Builder
	section.WriteString("Residual review findings filed for pre-release triage:")
	for _, link := range links {
		title := NonClosingReferences(strings.Join(strings.Fields(link.Title), " "))
		fmt.Fprintf(&section, "\n- #%d: %s", link.Number, title)
	}
	return section.String()
}

func AppliedReviewStatus(next, verdict string) string {
	if next == "open_pr" && verdict == "fix_required" {
		return "residual"
	}
	return map[string]string{"open_pr": "clean", "fix": "fix_required", "blocked": "blocked"}[next]
}

func validResidualTriage(input *pyjson.Object) bool {
	if input.Get("review_status") != "residual" {
		return true
	}
	findings, _ := input.Get("must_fix").([]any)
	return input.Get("source_review_status") == "fix_required" && input.Get("next_step") == "open_pr" && len(findings) > 0
}

func Triage(input *pyjson.Object) (*pyjson.Object, error) {
	if !validResidualTriage(input) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "residual triage requires an authorized final review with accepted findings")
	}
	action := map[string]string{"open_pr": "prepare_pr", "fix": "fix", "blocked": "human_attention"}[Text(input, "next_step")]
	if action == "" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassKeyError, pyjson.Repr(input.Get("next_step")))
	}
	summary := input.Get("review_summary")
	if !pyjson.Truthy(summary) {
		summary = input.Get("review_status")
	}
	var reason any
	if action == "human_attention" {
		if reviewprotocol.RequiresEngineerFollowup(input.Get("source_review_status"), input.Get("blocker_kind")) {
			reason = "Review fix-round budget exhausted. " + pyjson.Str(summary)
		} else {
			reason = "Review blocked (blocker_kind=" + pyjson.Str(input.Get("blocker_kind")) + "). " + pyjson.Str(summary)
		}
	}
	return pyjson.O("action", action, "summary", summary, "instructions", nil, "title", nil, "body", nil, "human_attention_reason", reason), nil
}
func Schema(kind string, input *pyjson.Object) (*pyjson.Object, error) {
	if kind == PlanningSynthesis {
		kind = "planning"
	}
	data, err := assets.ReadFile("assets/" + kind + ".json")
	if err != nil {
		return nil, err
	}
	v, err := pyjson.Decode(data)
	if err != nil {
		return nil, err
	}
	schema := v.(*pyjson.Object)
	if kind == "review_selection" && input.Get("profile_options") != nil {
		config := Object(Object(schema.Get("properties")).Get("configuration"))
		config.Set("properties", pyjson.O("profile", pyjson.O("type", "string", "enum", input.Get("profile_options"))))
		config.Set("required", []any{"profile"})
	}
	return schema, nil
}
func Prompt(kind string, input *pyjson.Object) (string, error) {
	prefix, err := assets.ReadFile("assets/" + kind + ".txt")
	if err != nil {
		return "", err
	}
	if kind == "pr_preparation" || kind == "fix_handoff" {
		input = publicationEvidence(input)
	}
	data, err := pyjson.Encode(input, pyjson.SortedUnicode)
	return strings.Replace(string(prefix), "{{default_contract}}", DefaultContract(), 1) + string(data), err
}
func MobileContract() string { b, _ := assets.ReadFile("assets/mobile.txt"); return string(b) }

// DefaultContract is the sole copy of the conditions every run's contract
// carries into planning, the Engineer handoff and the review request.
func DefaultContract() string {
	b, _ := assets.ReadFile("assets/default_contract.txt")
	return string(b)
}
