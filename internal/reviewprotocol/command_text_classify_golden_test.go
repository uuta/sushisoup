package reviewprotocol_test

import (
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCommandTextClassifyGolden(t *testing.T) {
	raw := readGolden(t, "command_text_classify_golden_test-1")
	value, e := pyjson.Decode([]byte(raw))
	if e != nil {
		t.Fatal(e)
	}
	for i, v := range value.([]any) {
		row := v.(*pyjson.Object)
		snapshots := []*pyjson.Object{}
		for _, v := range row.Get("snapshots").([]any) {
			snapshots = append(snapshots, v.(*pyjson.Object))
		}
		got, e := pyjson.Encode(reviewprotocol.Classify(snapshots, false, false, false), pyjson.Canonical)
		if e != nil {
			t.Fatal(e)
		}
		want, e := pyjson.Encode(row.Get("assessment"), pyjson.Canonical)
		if e != nil {
			t.Fatal(e)
		}
		if string(got) != string(want) {
			t.Errorf("classify %d differs: %s / %s", i, got, want)
		}
	}
}
