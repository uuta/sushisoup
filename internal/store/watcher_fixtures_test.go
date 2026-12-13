package store

import (
	"encoding/json"
	"math/big"
	"reflect"

	"github.com/uuta/sushisoup/internal/herdr"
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

func fixtureJSON(value any) *pyjson.Object {
	switch value := value.(type) {
	case *pyjson.Object:
		return value
	case herdr.Delivery:
		decoded, err := pyjson.Decode(value.Payload)
		if err == nil {
			return decoded.(*pyjson.Object)
		}
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	result, err := pyjson.Decode(raw)
	if err != nil {
		panic(err)
	}
	if result == nil {
		return nil
	}
	return result.(*pyjson.Object)
}

func fixtureInteger(value any) *big.Int {
	switch n := value.(type) {
	case *big.Int:
		return n
	case int:
		return big.NewInt(int64(n))
	case int64:
		return big.NewInt(n)
	}
	return nil
}

func fixtureEqual(a, b any) bool {
	normalize := func(v any) any {
		if v == nil {
			return nil
		}
		t := reflect.TypeOf(v)
		if t.Kind() == reflect.Struct || t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct && t.Elem().Name() != "Int" && t.Elem().Name() != "Object" {
			return fixtureJSON(v)
		}
		return v
	}
	return pyjson.Equal(normalize(a), normalize(b))
}
