package pyjson

import (
	"math"
	"testing"
)

func TestPythonTruthiness(t *testing.T) {
	for _, v := range []any{nil, false, "", O(), []any{}, int64(0), float64(0)} {
		if Truthy(v) {
			t.Errorf("falsy value accepted: %v", v)
		}
	}
	for _, v := range []any{"no", "yes", O("v", nil), []any{nil}, int64(-1), math.NaN()} {
		if !Truthy(v) {
			t.Errorf("truthy value refused: %v", v)
		}
	}
}
