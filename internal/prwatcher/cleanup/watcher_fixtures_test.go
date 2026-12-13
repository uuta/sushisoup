package cleanup

import (
	"encoding/json"
	"reflect"

	"github.com/stretchr/testify/mock"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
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

func fixtureRows[T any](rows []*pyjson.Object) []*T {
	if rows == nil {
		return nil
	}
	result := make([]*T, len(rows))
	for i, row := range rows {
		result[i] = fixtureAs[T](row)
	}
	return result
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

func fixtureMatch[T any](expected any) any {
	row, ok := expected.(*pyjson.Object)
	if !ok {
		return expected
	}
	return mock.MatchedBy(func(actual T) bool {
		if _, ok := any(actual).(store.WatcherEvent); ok {
			return fixtureEqual(actual, row)
		}
		raw, err := pyjson.EncodeEvidence(row, pyjson.Unicode)
		if err != nil {
			panic(err)
		}
		var typed T
		if err := json.Unmarshal(raw, &typed); err != nil {
			panic(err)
		}
		return fixtureEqual(actual, typed)
	})
}

func fixturePredicate[T any](predicate func(*pyjson.Object) bool) any {
	return mock.MatchedBy(func(actual T) bool { return predicate(fixtureJSON(actual)) })
}
