package reviewprotocol

import (
	"math/big"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
)

func bigInt(value int64) *big.Int { return big.NewInt(value) }

const Standard = "standard/v1"
const Lightweight = "lightweight/v1"

// MaxExecutionAttempts includes the initial execution and its one allowed retry.
const MaxExecutionAttempts = 2

var lensPolicies = []struct{ name, engine, model, effort string }{
	{"requirements", "codex", "gpt-6.1-sol", "low"},
	{"correctness", "codex", "gpt-6.1-sol", "medium"},
	{"security", "codex", "gpt-6.1-sol", "medium"},
	{"resilience", "codex", "gpt-6.1-sol", "low"},
	{"reuse", "codex", "gpt-6.1-sol", "low"},
	{"concurrency", "codex", "gpt-6.1-sol", "medium"},
	{"data-migration", "codex", "gpt-6.1-sol", "medium"},
	{"api-contract", "codex", "gpt-6.1-sol", "medium"},
	{"ui-visual", "claude", "claude-opus-5-5", "high"},
	{"i18n-a11y", "claude", "claude-opus-5-5", "medium"},
}

func Specification(profile string) (*pyjson.Object, error) {
	if profile == Lightweight {
		return pyjson.O("profile", profile, "floor", []any{"combined"}, "lenses", pyjson.O("combined", []any{"codex", "gpt-6.1-sol", "low"}), "manager", []any{"codex", "gpt-6.1-sol", "medium"}, "optional_cap", 0), nil
	}
	if profile != Standard {
		return nil, NewError(ClassValueError, "unsupported persisted review profile version")
	}
	lenses := pyjson.O()
	for _, p := range lensPolicies {
		lenses.Set(p.name, []any{p.engine, p.model, p.effort})
	}
	return pyjson.O("profile", profile, "floor", []any{"requirements", "correctness", "security"}, "lenses", lenses, "manager", []any{"codex", "gpt-6.1-sol", "low"}, "optional_cap", 2), nil
}

func ValidateSpecification(value any) (*pyjson.Object, error) {
	o, ok := value.(*pyjson.Object)
	if !ok || !shape(o, "profile", "floor", "lenses", "manager", "optional_cap") || !member(o.Get("profile"), Standard, Lightweight) {
		return nil, NewError(ClassValueError, "unsupported persisted review profile version/specification")
	}
	expected, _ := Specification(o.Get("profile").(string))
	lenses, ok := o.Get("lenses").(*pyjson.Object)
	capValue, isInt := integer(o.Get("optional_cap"))
	expectedCap, _ := integer(expected.Get("optional_cap"))
	if !pyjson.Equal(o.Get("floor"), expected.Get("floor")) || !ok || !shape(lenses, expected.Get("lenses").(*pyjson.Object).Keys()...) || !isInt || capValue.Cmp(expectedCap) != 0 {
		return nil, NewError(ClassValueError, "invalid persisted review graph")
	}
	policies := append([]pyjson.Field{}, lenses.Fields...)
	policies = append(policies, pyjson.Field{Key: "manager", Value: o.Get("manager")})
	for _, field := range policies {
		p, ok := field.Value.([]any)
		if !ok || len(p) != 3 || !member(p[0], "codex", "claude", "opencode", "agy", "sakana") || !nonempty(p[1]) || !nonempty(p[2]) || strings.Contains(pytext.Lower(pyjson.Str(p[1])), "astra") {
			return nil, NewError(ClassValueError, "unsupported review model/effort (Astra is prohibited)")
		}
	}
	return o, nil
}

func RequestSpecification(request *pyjson.Object) (*pyjson.Object, error) {
	if value, present := request.Lookup("review_profile"); present {
		return ValidateSpecification(value)
	}
	return Specification(Standard)
}

func ResolveRequest(candidate, selected *pyjson.Object) (*pyjson.Object, error) {
	options, present := candidate.Lookup("profile_options")
	if !present {
		if selected == nil || len(selected.Fields) != 0 {
			return nil, NewError(ClassValueError, "legacy review input requires its original configuration")
		}
		return candidate.Copy(), nil
	}
	if _, err := ValidateSpecification(selected); err != nil {
		return nil, err
	}
	permitted, ok := options.(*pyjson.Object)
	if !ok || !pyjson.Equal(permitted.Get(selected.Get("profile").(string)), selected) {
		return nil, NewError(ClassValueError, "profile is not permitted by the accepted candidate")
	}
	result := candidate.Copy()
	result.Delete("profile_options")
	result.Set("review_profile", selected.Copy())
	if selected.Get("profile") == Lightweight {
		result.Set("lenses", []any{"combined"})
		result.Set("optional_lenses", pyjson.O())
		result.Set("dropped_lenses", pyjson.O())
	}
	return result, nil
}

func ValidateDiffManifest(value any) (*pyjson.Object, error) {
	o, ok := value.(*pyjson.Object)
	if !ok || !shape(o, "kind", "base_sha", "head_sha", "artifact_relative_path", "sha256", "bytes", "stat", "name_status") {
		return nil, NewError(ClassValueError, "diff must be non-empty inline text or an exact artifact manifest")
	}
	valid := o.Get("kind") == "review-diff-artifact/v1"
	for _, key := range []string{"base_sha", "head_sha", "artifact_relative_path"} {
		s, ok := o.Get(key).(string)
		valid = valid && ok && s != ""
	}
	hash, ok := o.Get("sha256").(string)
	n, isInt := integer(o.Get("bytes"))
	if !valid || !ok || !hexDigest(hash) || !isInt || n.Cmp(bigInt(256*1024)) <= 0 {
		return nil, NewError(ClassValueError, "diff artifact manifest identity is invalid")
	}
	for _, pair := range [][2]string{{"stat", "stat"}, {"name_status", "name-status"}} {
		s, ok := o.Get(pair[0]).(*pyjson.Object)
		valid := ok && shape(s, "text", "sha256", "bytes", "truncated")
		if valid {
			text, isText := s.Get("text").(string)
			hash, isHash := s.Get("sha256").(string)
			n, isInt := integer(s.Get("bytes"))
			_, isBool := s.Get("truncated").(bool)
			valid = isText && len(text) <= 32*1024 && isHash && hexDigest(hash) && isInt && n.Sign() >= 0 && isBool
		}
		if !valid {
			return nil, NewError(ClassValueError, "diff artifact "+pair[1]+" summary is invalid")
		}
	}
	return o, nil
}

func ValidateRequest(value any) (*pyjson.Object, error) {
	r, ok := value.(*pyjson.Object)
	if !ok || r == nil {
		return nil, NewError(ClassValueError, "request must be an object")
	}
	for _, name := range []string{"contract", "verification"} {
		if !nonempty(r.Get(name)) {
			return nil, NewError(ClassValueError, "request requires non-empty "+name)
		}
	}
	if diff, ok := r.Get("diff").(string); ok {
		head, _ := r.Get("head_sha").(string)
		paths, hasPaths := r.Get("directly_affected_paths").([]any)
		evidenceOnly := diff == "" && r.Get("review_mode") == "follow_up" &&
			len(head) == 40 && strings.Trim(head, "0123456789abcdef") == "" &&
			head == r.Get("reviewed_from_sha") && hasPaths && len(paths) == 0
		if pytext.Strip(diff) == "" && !evidenceOnly {
			return nil, NewError(ClassValueError, "request requires non-empty diff")
		}
	} else if _, err := ValidateDiffManifest(r.Get("diff")); err != nil {
		return nil, err
	}
	p, err := RequestSpecification(r)
	if err != nil {
		return nil, err
	}
	floor := array(p.Get("floor"))
	lenses, ok := r.Get("lenses").([]any)
	if !ok {
		return nil, NewError(ClassValueError, "lenses must be a list of names")
	}
	for _, lens := range lenses {
		if _, ok := lens.(string); !ok {
			return nil, NewError(ClassValueError, "lenses must be a list of names")
		}
	}
	valid := len(lenses) >= len(floor)
	known := p.Get("lenses").(*pyjson.Object)
	seen := map[string]bool{}
	for i, lens := range lenses {
		name := lens.(string)
		_, present := known.Lookup(name)
		if !present || seen[name] || i < len(floor) && !pyjson.Equal(lens, floor[i]) {
			valid = false
		}
		seen[name] = true
	}
	if !valid {
		return nil, NewError(ClassValueError, "request must list requirements, correctness, security first, exactly once, followed only by known optional candidates")
	}
	optional := pyjson.O()
	if v, present := r.Lookup("optional_lenses"); present {
		optional, _ = v.(*pyjson.Object)
	}
	names := []string{}
	for _, v := range lenses[len(floor):] {
		names = append(names, v.(string))
	}
	if !shape(optional, names...) {
		return nil, NewError(ClassValueError, "optional_lenses must record policy evidence for every optional candidate")
	}
	for _, field := range optional.Fields {
		gate, ok := field.Value.(*pyjson.Object)
		if !ok || !member(gate.Get("criterion"), "contract_evidence", "floor_confirmation", "manager_high_risk") || !nonempty(gate.Get("evidence")) {
			return nil, NewError(ClassValueError, "optional lens "+field.Key+" requires a supported criterion and concrete evidence")
		}
	}
	dropped, ok := r.Get("dropped_lenses").(*pyjson.Object)
	valid = ok
	if ok {
		all, _ := Specification(Standard)
		for _, f := range dropped.Fields {
			_, known := all.Get("lenses").(*pyjson.Object).Lookup(f.Key)
			if !known || seen[f.Key] || !nonempty(f.Value) {
				valid = false
			}
		}
	}
	if !valid {
		return nil, NewError(ClassValueError, "record dropped optional lenses with reasons (empty object if none)")
	}
	if _, present := r.Lookup("prior_decisions"); present {
		return nil, NewError(ClassValueError, "prior_decisions is obsolete; follow-up carries only prior accepted findings")
	}
	return r, nil
}

func SelectOptionalLenses(request, floorResults, routing *pyjson.Object) ([]any, *pyjson.Object, error) {
	profile, err := RequestSpecification(request)
	if err != nil {
		return nil, nil, err
	}
	hasFinding := false
	for _, f := range floorResults.Fields {
		if result, ok := f.Value.(*pyjson.Object); ok && len(array(result.Get("must_fix"))) > 0 {
			hasFinding = true
		}
	}
	launched := []any{}
	decisions := pyjson.O()
	capValue, _ := integer(profile.Get("optional_cap"))
	optional, _ := request.Get("optional_lenses").(*pyjson.Object)
	for _, value := range array(request.Get("lenses"))[len(array(profile.Get("floor"))):] {
		name := value.(string)
		gate := optional.Get(name).(*pyjson.Object)
		criterion := gate.Get("criterion")
		route, _ := routing.Get(name).(*pyjson.Object)
		reason := ""
		launch := false
		switch {
		case criterion == "manager_high_risk" && (route == nil || route.Get("launch") != true):
			reason = "skipped: post-floor manager launch confirmation is required"
			if route != nil {
				reason = "skipped: post-floor manager did not confirm launch: " + pyjson.Str(route.Get("reason"))
			}
		case criterion == "floor_confirmation" && !hasFinding:
			reason = "skipped: floor completed without a finding needing specialist confirmation"
		case int64(len(launched)) >= capValue.Int64():
			reason = "skipped: post-floor optional cap of 2 reached"
		default:
			launch = true
			launched = append(launched, name)
			if criterion == "manager_high_risk" {
				reason = "launched: post-floor manager confirmed: " + pyjson.Str(route.Get("reason"))
			} else {
				reason = "launched: " + pyjson.Str(criterion) + ": " + pytext.Strip(pyjson.Str(gate.Get("evidence")))
			}
		}
		decisions.Set(name, pyjson.O("launched", launch, "reason", reason))
	}
	return launched, decisions, nil
}

func PolicyForLens(request *pyjson.Object, name string) ([]any, error) {
	profile, err := RequestSpecification(request)
	if err != nil {
		return nil, err
	}
	policy, ok := profile.Get("lenses").(*pyjson.Object).Get(name).([]any)
	if !ok {
		return nil, missing(name)
	}
	policy = append([]any{}, policy...)
	if optional, ok := request.Get("optional_lenses").(*pyjson.Object); ok {
		if gate, ok := optional.Get(name).(*pyjson.Object); ok && gate.Get("criterion") == "manager_high_risk" && policy[0] == "codex" {
			policy[2] = "medium"
		}
	}
	return policy, nil
}
