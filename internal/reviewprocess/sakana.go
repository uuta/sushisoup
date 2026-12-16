package reviewprocess

import (
	"encoding/json"
	"strings"
)

func stripSakanaSessionTitle(text string) string {
	const tag = "<!--pragma[@std/session-title]"
	if !strings.Contains(text, tag) {
		return text
	}
	// Find the end of the JSON value first so a tag in a JSON string is retained.
	decoder := json.NewDecoder(strings.NewReader(text))
	var value json.RawMessage
	if decoder.Decode(&value) != nil {
		return text
	}
	tail := strings.TrimSpace(text[decoder.InputOffset():])
	body, tagged := strings.CutPrefix(tail, tag)
	_, rest, closed := strings.Cut(body, "-->")
	if tagged && closed && rest == "" {
		return string(value)
	}
	return text
}
