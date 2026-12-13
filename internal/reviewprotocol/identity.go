package reviewprotocol

import (
	"crypto/sha256"
	"fmt"
	"sort"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
)

func missing(key string) error { return NewError(ClassKeyError, pytext.Repr(key)) }

func FindingIdentity(finding any) ([]any, error) {
	object, ok := finding.(*pyjson.Object)
	if !ok || object == nil {
		return nil, NewError(ClassTypeError, "finding is not an object")
	}
	identity := []any{}
	for _, key := range []string{"title", "description", "location", "evidence", "contract"} {
		value, ok := object.Lookup(key)
		if !ok {
			return nil, missing(key)
		}
		identity = append(identity, pytext.Fold(pytext.Strip(pyjson.Str(value))))
	}
	return identity, nil
}
func FindingCandidateID(finding any) (string, error) {
	identity, err := FindingIdentity(finding)
	if err != nil {
		return "", err
	}
	return contentHash(identity)
}
func FindingSHA256(finding any) (string, error) { return contentHash(finding) }
func contentHash(value any) (string, error) {
	raw, err := pyjson.Encode(value, pyjson.Canonical)
	if err != nil {
		return "", NewError(ClassUnicodeEncodeError, err.Error())
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), nil
}

func ManagerCandidates(lenses *pyjson.Object) ([]any, error) {
	type candidate struct {
		id                 string
		finding            any
		lenses, categories map[string]bool
	}
	byID := map[string]*candidate{}
	var order []string
	for _, lens := range lenses.Fields {
		result, ok := lens.Value.(*pyjson.Object)
		if !ok {
			return nil, NewError(ClassTypeError, "lens result is not an object")
		}
		for _, category := range []string{"must_fix", "optional"} {
			value, exists := result.Lookup(category)
			if !exists {
				return nil, missing(category)
			}
			findings, ok := value.([]any)
			if !ok {
				return nil, NewError(ClassTypeError, "findings are not an array")
			}
			for _, finding := range findings {
				id, err := FindingCandidateID(finding)
				if err != nil {
					return nil, err
				}
				c := byID[id]
				if c == nil {
					c = &candidate{id, finding, map[string]bool{}, map[string]bool{}}
					byID[id] = c
					order = append(order, id)
				}
				c.lenses[lens.Key] = true
				c.categories[category] = true
			}
		}
	}
	result := []any{}
	for _, id := range order {
		c := byID[id]
		result = append(result, pyjson.O("candidate_id", c.id, "source_lenses", sorted(c.lenses), "source_categories", sorted(c.categories), "finding", c.finding))
	}
	return result, nil
}
func sorted(set map[string]bool) []any {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]any, len(keys))
	for i, key := range keys {
		out[i] = key
	}
	return out
}
