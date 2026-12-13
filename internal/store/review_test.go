package store

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestReviewArtifactAnchorValidationBeforeDB(t *testing.T) {
	for _, anchor := range []*ReviewArtifactHashes{
		{},
		{Version: 1, Manager: strings.Repeat("0", 64), Lenses: map[string]string{}},
		{Version: 1, Manager: strings.Repeat("g", 64), Lenses: map[string]string{"requirements": strings.Repeat("0", 64)}},
		{Version: 1, Manager: strings.Repeat("0", 64), Lenses: map[string]string{"\u001c": strings.Repeat("0", 64)}},
	} {
		_, err := new(Store).ReviewTransition("unused", "unused", "running", "publishing", ReviewTransition{Artifacts: anchor})
		var typed *reviewprotocol.Error
		if !errors.As(err, &typed) || typed.Class != "ValueError" {
			t.Fatalf("invalid anchor reached DB: %v", err)
		}
	}
}

func TestReviewGenerationShape(t *testing.T) {
	for _, tc := range []struct{ value, want any }{{nil, 0}, {true, 0}, {"1", 0}, {1.0, 0}, {big.NewInt(-1), 0}, {big.NewInt(3), 3}} {
		if got := ReviewGeneration(pyjson.O("local_review_generation", tc.value)); !pyjson.Equal(got, tc.want) {
			t.Fatalf("generation %v: %v", tc.value, got)
		}
	}
}
