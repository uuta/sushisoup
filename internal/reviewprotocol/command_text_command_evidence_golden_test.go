package reviewprotocol_test

import (
	"encoding/json"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCommandTextCommandEvidenceGolden(t *testing.T) {
	inputs := []string{`{"commands":[{"command":"x","outcome":"ok"}]}`, `{"commands":[{"command":"x","outcome":"ok"}],"outcomes":null}`, `{"commands":["x"],"outcomes":["ok"]}`, `{"commands":["\u001c"],"outcomes":["ok"]}`, `{"commands":["x"],"outcomes":["\u3000"]}`, `{"commands":["x"],"outcomes":[]}`, `{"commands":[1],"outcomes":["ok"]}`, `{"commands":[],"outcomes":[]}`, `{"commands":[{"command":"x","outcome":null}]}`}
	raw := readGolden(t, "command_text_command_evidence_golden_test-1")
	var want []bool
	json.Unmarshal([]byte(raw), &want)
	for i, s := range inputs {
		v, _ := pyjson.Decode([]byte(s))
		if got := reviewprotocol.HasCommandEvidence(v); got != want[i] {
			t.Errorf("command evidence %s differs", s)
		}
	}
}
