package pyuuid_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyuuid"
)

func TestCommandTextUUIDGolden(t *testing.T) {
	const commandStepID = "8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b"
	spellings := []string{commandStepID, strings.ToUpper(commandStepID), "{" + commandStepID + "}", "urn:uuid:" + commandStepID, "URN:UUID:" + commandStepID, " f6e0b3c1d2a4e5f9a7b0c1d2e3f4a5b", "+0x" + strings.Repeat("a", 29), "0_" + strings.Repeat("a", 30), "_" + strings.Repeat("a", 31), "0x_" + strings.Repeat("a", 29), "urn:" + strings.Repeat("a", 16) + "uuid:" + strings.Repeat("b", 16), strings.Repeat("１", 32)}
	raw := readGolden(t, "command_text_uuid_golden_test-1")
	var want []*string
	json.Unmarshal([]byte(raw), &want)
	for i, s := range spellings {
		got, e := pyuuid.Parse(s)
		if want[i] == nil {
			if e == nil {
				t.Errorf("unexpected UUID %q => %s", s, got)
			}
		} else if e != nil || got != *want[i] {
			t.Errorf("UUID %q => %s %v; want %s", s, got, e, *want[i])
		}
	}
	generation := "d81cb84c-803b-4e70-835a-99702c108cac"
	payload := pyjson.O("base_sha", strings.Repeat("a", 40), "submitted_head_sha", strings.Repeat("b", 40), "result_kind", "candidate", "verification_evidence", pyjson.O("commands", []any{"x"}, "outcomes", []any{"ok"}), "details", pyjson.O())
	encoded, _ := pyjson.Encode(payload, pyjson.Canonical)
	hash := fmt.Sprintf("%x", sha256.Sum256(encoded))
	for _, step := range []string{commandStepID, strings.ToUpper(commandStepID)} {
		assignment, _ := pyuuid.V5(step, generation)
		namespace, _ := pyuuid.V5(assignment, hash)
		for i, label := range []string{"engineer-submission", "review-selection-step", "review-selection", "review-execution"} {
			got, _ := pyuuid.V5(namespace, label)
			want := []string{"0a073751-3ecd-56f7-a94a-ea7509197ee0", "e16b2a4f-1aa9-5540-a68b-b2afed002395", "9f4f36a4-9f6c-52b1-b406-c947abb782ee", "57cfe34d-3f72-5082-9cc2-1abf1ec0b51b"}[i]
			if got != want {
				t.Errorf("v5 %s=%s want %s", label, got, want)
			}
		}
	}
}
