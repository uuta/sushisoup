package reviewprotocol_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestReviewTextFindingHashesGolden(t *testing.T) {
	finding := unicodeFinding("fixture", "HİGH")
	raw := readGolden(t, "review_text_finding_hashes_golden_test-1")
	var expected []string
	if err := json.Unmarshal([]byte(raw), &expected); err != nil {
		t.Fatal(err)
	}
	value, err := pyjson.Decode([]byte(jsonText(finding)))
	if err != nil {
		t.Fatal(err)
	}
	id, err := reviewprotocol.FindingCandidateID(value)
	if err != nil || id != expected[0] {
		t.Errorf("candidate hash: %s %v", id, err)
	}
	sha, err := reviewprotocol.FindingSHA256(value)
	if err != nil || sha != expected[1] {
		t.Errorf("finding hash: %s %v", sha, err)
	}
	if pytext.Lower(finding["severity"]) != "hi\u0307gh" {
		t.Error(fmt.Sprintf("dotted-I severity lower: %q", pytext.Lower(finding["severity"])))
	}
}
func unicodeFinding(id, severity string) map[string]string {
	return map[string]string{"id": id, "title": "\x1c\x1d\x1e\x1f\u0085\u00a0\u3000Straße ﬁle İ Σ\u3000\u00a0\u0085\x1f\x1e\x1d\x1c", "description": "Concrete reachable failure", "location": "content:1", "severity": severity, "evidence": "Observed fixture evidence", "contract": "Required fixture behavior"}
}
