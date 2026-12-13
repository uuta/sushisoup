package pmprotocol_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestPMProtocolGolden(t *testing.T) {
	for _, kind := range []string{"planning", "review_selection", "triage", "fix_handoff", "pr_preparation"} {
		for _, profiles := range []bool{false, true} {
			input := pyjson.O("z", "日本語\x1c", "a", pyjson.O("y", 2, "b", 1))
			if profiles {
				input.Set("profile_options", []any{"standard/v1", "lightweight/v1"})
			}
			oracle := readGolden(t, "pm_protocol_golden_test-"+kind+"-"+jsonText(profiles))
			var want struct{ Prompt, Schema string }
			if err := json.Unmarshal([]byte(oracle), &want); err != nil {
				t.Fatal(err)
			}
			prompt, err := pmprotocol.Prompt(kind, input)
			if err != nil || prompt != strings.Replace(want.Prompt, "{{default_contract}}", pmprotocol.DefaultContract(), 1) {
				t.Errorf("%s prompt mismatch: %v", kind, err)
			}
			schema, err := pmprotocol.Schema(kind, input)
			if err != nil {
				t.Fatal(err)
			}
			data, err := pyjson.Encode(schema, pyjson.ASCII)
			if err != nil || string(data) != want.Schema {
				t.Errorf("%s schema mismatch: %v", kind, err)
			}
		}
	}
}
