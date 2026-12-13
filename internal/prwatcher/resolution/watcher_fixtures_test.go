package resolution

import (
	"encoding/json"

	"github.com/uuta/sushisoup/internal/pyjson"
)

func fixtureAs[T any](value *pyjson.Object) *T {
	if value == nil {
		return nil
	}
	raw, err := pyjson.EncodeEvidence(value, pyjson.Unicode)
	if err != nil {
		panic(err)
	}
	var result T
	if err := json.Unmarshal(raw, &result); err != nil {
		panic(err)
	}
	return &result
}
