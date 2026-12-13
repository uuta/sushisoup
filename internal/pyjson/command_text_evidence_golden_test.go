package pyjson_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestCommandTextEvidenceGolden(t *testing.T) {
	inputs := [][]byte{}
	for _, s := range []string{`{"x":NaN}`, `{"x":Infinity}`, `{"x":-Infinity}`, `{"x":1E400}`, `{"x":1e-400}`, `{"x":-0.0}`, `{"x":` + strings.Repeat("9", 4300) + `}`, `{"x":` + strings.Repeat("9", 4301) + `}`, `{"x":1,"x":2}`, " \t{\"x\":1}\r\n", "\ufeff{}", `{"x":nan}`, `-NaN`, `1NaN`, `NaN1`, `Infinity0`, `1Infinity`, `-Infinity0`, `[NaN Infinity]`, `[NaN,Infinity,-Infinity]`, `{"x":"\ud800"}`, `{"x":"\ude00\ud83d"}`, "{\"x\":\"\xff\"}", "{\"x\":\xff}"} {
		inputs = append(inputs, []byte(s))
	}
	raw := readGolden(t, "command_text_evidence_golden_test-1")
	var want [][2]string
	json.Unmarshal([]byte(raw), &want)
	for i, b := range inputs {
		got := [2]string{"ok", ""}
		v, e := pyjson.DecodeWithOptions(b, pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
		if e != nil {
			got[0] = "syntax"
		} else {
			raw, e := pyjson.EncodeEvidence(v, pyjson.Canonical)
			if e != nil {
				got[0] = "encoding"
			} else {
				got[1] = string(raw)
			}
		}
		if got != want[i] {
			t.Errorf("evidence case %d: %q vs %q", i, got, want[i])
		}
	}
}
