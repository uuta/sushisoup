package reviewprotocol

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestOpencodeProfilePolicies(t *testing.T) {
	testProfilePolicies(t, "opencode", "anthropic/model")
}

func TestAgyProfilePolicies(t *testing.T) {
	testProfilePolicies(t, "agy", "gemini-4-carbon")
}

func TestSakanaProfilePolicies(t *testing.T) {
	testProfilePolicies(t, "sakana", "fugu-max")
}

func testProfilePolicies(t *testing.T, engine, model string) {
	t.Helper()
	for _, name := range []string{Standard, Lightweight} {
		spec, err := Specification(name)
		require.NoError(t, err)
		lenses := spec.Get("lenses").(*pyjson.Object)
		for _, key := range lenses.Keys() {
			lenses.Set(key, []any{engine, model, "high"})
		}
		spec.Set("manager", []any{engine, model, "high"})
		_, err = ValidateSpecification(spec)
		require.NoError(t, err)
	}
}
