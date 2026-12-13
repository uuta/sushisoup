package pyjson_test

import (
	"encoding/json"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestReviewTextJSONModesGolden(t *testing.T) {
	payloads := []string{`{"z":1,"a":2,"z":1.0}`, `[1.0,1e16,1e-05,0.1,1234567.0,1e15,-0.0,5e-324,1.7976931348623157e+308]`, `{"text":"\u007f\u2028\u2029\ud83d\ude00\u001c\n\t\b\f\r\u0000"}`, `{"integer":123456789012345678901234567890}`}
	raw := readGolden(t, "review_text_json_modes_golden_test-1")
	var expected [][]string
	if err := json.Unmarshal([]byte(raw), &expected); err != nil {
		t.Fatal(err)
	}
	for i, payload := range payloads {
		value, err := pyjson.Decode([]byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		for mode := pyjson.Canonical; mode <= pyjson.Indent; mode++ {
			got, err := pyjson.Encode(value, mode)
			if err != nil || string(got) != expected[i][mode] {
				t.Errorf("payload %d mode %d: want %q got %q (%v)", i, mode, expected[i][mode], got, err)
			}
		}
	}
	invalid := [][]byte{{'"', 255, '"'}, {'"', 0xe3, 0x81, '"'}, {'"', 0xed, 0xa0, 0x80, '"'}}
	raw = readGolden(t, "review_text_json_modes_golden_test-2")
	var status []string
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		t.Fatal(err)
	}
	for i, data := range invalid {
		if _, err := pyjson.Decode(data); err == nil {
			t.Errorf("Go accepted invalid bytes %x", data)
		}
		want := "UnicodeDecodeError"
		if i == 2 {
			want = "accepted"
		}
		if status[i] != want {
			t.Errorf("Python decoding %x: want %s got %s", data, want, status[i])
		}
	}
}
