package reviewprotocol

import (
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
)

func shape(o *pyjson.Object, keys ...string) bool {
	if o == nil || len(o.Fields) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := o.Lookup(key); !ok {
			return false
		}
	}
	return true
}
func member(value any, choices ...string) bool {
	s, ok := value.(string)
	if !ok {
		return false
	}
	for _, choice := range choices {
		if s == choice {
			return true
		}
	}
	return false
}
func nonempty(value any) bool { s, ok := value.(string); return ok && pytext.Strip(s) != "" }
func array(value any) []any   { a, _ := value.([]any); return a }
func integer(value any) (*big.Int, bool) {
	switch v := value.(type) {
	case *big.Int:
		return v, true
	case int:
		return big.NewInt(int64(v)), true
	case int64:
		return big.NewInt(v), true
	default:
		return nil, false
	}
}
func distinctStrings(value any, nonblank bool) bool {
	a, ok := value.([]any)
	if !ok {
		return false
	}
	seen := map[string]bool{}
	for _, v := range a {
		s, ok := v.(string)
		if !ok || nonblank && pytext.Strip(s) == "" || seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}

// ValidateReviewResult is the shared, intentionally permissive lens contract.
// The manager's stricter schema is checked separately below.
func ValidateReviewResult(value any, where string, requireBlocker bool) (*pyjson.Object, error) {
	fail := func(message string) (*pyjson.Object, error) {
		return nil, NewError(ClassReviewResultError, where+" "+message)
	}
	doc, ok := value.(*pyjson.Object)
	if !ok || doc == nil {
		return fail("must be a JSON object")
	}
	if !member(doc.Get("status"), "clean", "fix_required", "blocked") {
		return fail("has unknown status")
	}
	for _, key := range []string{"must_fix", "optional", "verification"} {
		if _, ok := doc.Get(key).([]any); !ok {
			return fail("field " + pytext.Repr(key) + " must be a JSON array")
		}
	}
	if ext, present := doc.Lookup("unverifiable_external"); present && !distinctStrings(ext, true) {
		return fail("unverifiable_external must contain distinct requirement strings")
	}
	if _, ok := doc.Get("summary").(string); !ok {
		return fail("field 'summary' must be a string")
	}
	if doc.Get("status") == "clean" && len(array(doc.Get("must_fix"))) > 0 {
		return fail("has status 'clean' but must_fix findings remain")
	}
	kind, present := doc.Lookup("blocker_kind")
	if requireBlocker && !present {
		return fail("requires blocker_kind for new reviewer output")
	}
	if doc.Get("status") == "blocked" {
		if kind != nil && !member(kind, "verification", "product", "permission", "budget") {
			return fail("has invalid blocker_kind")
		}
		if requireBlocker && kind == nil {
			return fail("blocked result requires blocker_kind")
		}
	} else if kind != nil {
		return fail("blocker_kind is valid only for blocked results")
	}
	return doc, nil
}

func SeverityRank(value any) (int, error) {
	s, ok := value.(string)
	if !ok {
		return 0, NewError(ClassAttributeError, "severity has no attribute 'lower'")
	}
	return map[string]int{"low": 1, "medium": 2, "high": 3, "critical": 4}[pytext.Lower(s)], nil
}

func NormalizeReviewResult(lenses, manager *pyjson.Object) (*pyjson.Object, error) {
	names := lenses.Keys()
	sort.Strings(names)
	ordered := []*pyjson.Object{}
	for _, name := range names {
		if lens, ok := lenses.Get(name).(*pyjson.Object); ok {
			ordered = append(ordered, lens)
		}
	}
	result := NormalizeExternalRequirements(manager, ordered...).Copy()
	for _, key := range []string{"must_fix", "optional"} {
		v, present := manager.Lookup(key)
		if !present {
			return nil, missing(key)
		}
		findings, ok := v.([]any)
		if !ok {
			return nil, NewError(ClassTypeError, "findings are not iterable")
		}
		positions := map[string]int{}
		normalized := []any{}
		for _, finding := range findings {
			id, err := FindingCandidateID(finding)
			if err != nil {
				return nil, err
			}
			if position, exists := positions[id]; exists {
				current := finding.(*pyjson.Object)
				prior := normalized[position].(*pyjson.Object)
				a, present := current.Lookup("severity")
				if !present {
					return nil, missing("severity")
				}
				b, present := prior.Lookup("severity")
				if !present {
					return nil, missing("severity")
				}
				x, err := SeverityRank(a)
				if err != nil {
					return nil, err
				}
				y, err := SeverityRank(b)
				if err != nil {
					return nil, err
				}
				if x > y {
					normalized[position] = finding
				}
			} else {
				positions[id] = len(normalized)
				normalized = append(normalized, finding)
			}
		}
		result.Set(key, normalized)
	}
	v, present := result.Lookup("verification")
	if !present {
		return nil, missing("verification")
	}
	verifications, ok := v.([]any)
	if !ok {
		return nil, NewError(ClassTypeError, "verification is not iterable")
	}
	unique := []any{}
	seen := map[string]bool{}
	for _, value := range verifications {
		s, ok := value.(string)
		if !ok {
			return nil, NewError(ClassTypeError, "unhashable verification")
		}
		if !seen[s] {
			unique = append(unique, s)
			seen[s] = true
		}
	}
	result.Set("verification", unique)
	status, present := result.Lookup("status")
	if !present {
		return nil, missing("status")
	}
	if status == "clean" && len(array(result.Get("must_fix"))) > 0 {
		result.Set("status", "fix_required")
	}
	if status == "blocked" && !member(result.Get("blocker_kind"), "verification", "product", "permission", "budget") {
		result.Set("blocker_kind", "verification")
	}
	return result, nil
}

func ValidateManagerResult(value any, candidates []any, allowResolved bool) (*pyjson.Object, error) {
	doc, ok := value.(*pyjson.Object)
	resolving := false
	if ok && doc != nil {
		doc = NormalizeExternalRequirements(doc)
		_, list := doc.Get("must_fix").([]any)
		resolving = doc.Get("status") == "blocked" && doc.Get("blocker_kind") == "verification" && list && len(array(doc.Get("must_fix"))) > 0
		if resolving {
			doc = doc.Copy()
			doc.Set("status", "fix_required")
			doc.Set("blocker_kind", nil)
			if a, ok := doc.Get("verification").([]any); ok && !contains(a, VerificationFollowup) {
				doc.Set("verification", append(append([]any{}, a...), VerificationFollowup))
			}
		}
	}
	if _, err := ValidateReviewResult(doc, "tmp/review-result.json", true); err != nil {
		return nil, err
	}
	fail := func(message string) (*pyjson.Object, error) { return nil, NewError(ClassValueError, message) }
	keys := []string{"status", "must_fix", "optional", "verification", "summary", "blocker_kind", "protocol", "triage_owner", "dispositions"}
	if _, present := doc.Lookup("unverifiable_external"); present {
		keys = append(keys, "unverifiable_external")
	}
	if !shape(doc, keys...) {
		return fail("manager result does not match MANAGER_SCHEMA fields")
	}
	for _, category := range []string{"must_fix", "optional"} {
		for _, f := range array(doc.Get(category)) {
			o, ok := f.(*pyjson.Object)
			if !ok || !shape(o, "id", "title", "description", "location", "severity", "evidence", "contract") {
				return fail("manager result does not match MANAGER_SCHEMA finding shape")
			}
			for _, field := range o.Fields {
				if _, ok := field.Value.(string); !ok {
					return fail("manager result does not match MANAGER_SCHEMA finding shape")
				}
			}
		}
	}
	if !distinctStrings(doc.Get("verification"), false) {
		return fail("manager result does not match MANAGER_SCHEMA verification shape")
	}
	dispositions, ok := doc.Get("dispositions").([]any)
	if doc.Get("protocol") != ManagerProtocol || doc.Get("triage_owner") != "serial_manager" || !ok {
		return fail("manager result requires the serial-manager disposition protocol")
	}
	expected := map[string]*pyjson.Object{}
	for _, value := range candidates {
		c, ok := value.(*pyjson.Object)
		if !ok {
			return fail("invalid candidate")
		}
		id, _ := c.Get("candidate_id").(string)
		expected[id] = c
	}
	seen := map[string]bool{}
	indexes := map[string][]int{"accepted_must_fix": {}, "accepted_optional": {}}
	escalated := false
	for _, value := range dispositions {
		d, ok := value.(*pyjson.Object)
		if !ok || !shape(d, "candidate_id", "source_lenses", "disposition", "reason", "result_finding_index") {
			return fail("invalid manager disposition shape")
		}
		id, ok := d.Get("candidate_id").(string)
		if !ok || len(id) != 71 || !strings.HasPrefix(id, "sha256:") || !hexDigest(id[7:]) {
			return fail("manager disposition candidate_id must be a sha256 identity")
		}
		if seen[id] {
			return fail("manager dispositions contain a duplicate candidate")
		}
		seen[id] = true
		if candidates != nil && expected[id] == nil {
			return fail("manager dispositions contain an unknown candidate")
		}
		sources := d.Get("source_lenses")
		if !distinctStrings(sources, true) || len(array(sources)) == 0 {
			return fail("manager disposition source_lenses are invalid")
		}
		sortedSources := append([]any{}, array(sources)...)
		sort.Slice(sortedSources, func(i, j int) bool { return sortedSources[i].(string) < sortedSources[j].(string) })
		if !pyjson.Equal(sources, sortedSources) {
			return fail("manager disposition source_lenses are invalid")
		}
		if candidates != nil && !pyjson.Equal(sources, expected[id].Get("source_lenses")) {
			return fail("manager disposition source_lenses do not match candidate")
		}
		kind, _ := d.Get("disposition").(string)
		if !member(kind, "accepted_must_fix", "accepted_optional", "rejected", "escalated") || !nonempty(d.Get("reason")) {
			return fail("manager disposition requires a supported category and reason")
		}
		if strings.HasPrefix(kind, "accepted_") {
			category := "optional"
			if kind == "accepted_must_fix" {
				category = "must_fix"
			}
			n, ok := integer(d.Get("result_finding_index"))
			if !ok || !n.IsInt64() || n.Sign() < 0 || n.Int64() >= int64(len(array(doc.Get(category)))) {
				return fail("accepted manager disposition must bind a result finding")
			}
			indexes[kind] = append(indexes[kind], int(n.Int64()))
		} else if d.Get("result_finding_index") != nil {
			return fail("rejected/escalated disposition cannot bind a result finding")
		}
		if kind == "escalated" {
			escalated = true
		}
	}
	if candidates != nil && len(seen) != len(expected) {
		return fail("manager dispositions must cover every candidate exactly once")
	}
	ids := []string{}
	for _, value := range candidates {
		c := value.(*pyjson.Object)
		if f, ok := c.Get("finding").(*pyjson.Object); ok {
			id, present := f.Lookup("id")
			if !present {
				id = ""
			}
			ids = append(ids, pyjson.Str(id))
		}
	}
	if SummaryRestatement(doc.Get("summary").(string), ids) {
		return fail("manager summary must not restate per-candidate dispositions; use dispositions")
	}
	for _, pair := range [][2]string{{"accepted_must_fix", "must_fix"}, {"accepted_optional", "optional"}} {
		seenHashes := map[string]bool{}
		findings := array(doc.Get(pair[1]))
		for _, f := range findings {
			hash, err := FindingSHA256(f)
			if err != nil {
				return nil, err
			}
			if seenHashes[hash] {
				return fail("manager result findings must match accepted dispositions exactly once")
			}
			seenHashes[hash] = true
		}
		numbers := indexes[pair[0]]
		sort.Ints(numbers)
		if len(numbers) != len(findings) {
			return fail("manager result findings must match accepted dispositions exactly once")
		}
		for i, n := range numbers {
			if i != n {
				return fail("manager result findings must match accepted dispositions exactly once")
			}
		}
	}
	mustFix := len(array(doc.Get("must_fix"))) > 0
	status := doc.Get("status")
	resolved := resolving || allowResolved && contains(array(doc.Get("verification")), VerificationFollowup)
	if status == "clean" && (mustFix || escalated) || status == "fix_required" && (!mustFix || escalated && !resolved) || status == "blocked" && len(dispositions) > 0 && !escalated {
		return fail("manager status contradicts its structured dispositions")
	}
	return doc, nil
}
func contains(values []any, value any) bool {
	for _, v := range values {
		if pyjson.Equal(v, value) {
			return true
		}
	}
	return false
}
func hexDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func MustFixCoordinates(value any) string {
	doc, ok := value.(*pyjson.Object)
	if !ok {
		return ""
	}
	entries := []string{}
	for _, value := range array(doc.Get("must_fix")) {
		f, ok := value.(*pyjson.Object)
		if !ok {
			continue
		}
		title, a := f.Get("title").(string)
		location, b := f.Get("location").(string)
		if !a || !b {
			continue
		}
		t, _ := pyjson.Encode(title, pyjson.Unicode)
		l, _ := pyjson.Encode(location, pyjson.Unicode)
		entries = append(entries, fmt.Sprintf("title=%s location=%s", t, l))
	}
	return strings.Join(entries, "; ")
}
