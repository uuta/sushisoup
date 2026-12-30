package prwatcher

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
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
	if run, ok := any(&result).(*store.WatcherRun); ok && run.RunID == "" {
		run.RunID = fixtureRunID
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
		decoded, _ := pyjson.Decode(value.Payload)
		object, _ := decoded.(*pyjson.Object)
		return object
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

func fixturePatch[T any](target *T, patch func(*pyjson.Object)) {
	row := fixtureJSON(target)
	patch(row)
	*target = *fixtureAs[T](row)
}

func fixtureSet[T any](target *T, key string, value any) {
	fixturePatch(target, func(row *pyjson.Object) { row.Set(key, value) })
}

func fixtureDelete[T any](target *T, key string) {
	fixturePatch(target, func(row *pyjson.Object) { row.Delete(key) })
}

func fixtureDelivery(row *pyjson.Object) herdr.Delivery {
	if row == nil {
		return herdr.Delivery{}
	}
	evidence, err := herdr.DeliveryEvidence(row)
	if err != nil {
		panic(err)
	}
	return evidence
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
		if run, ok := any(typed).(*store.WatcherRun); ok && run.RunID == "" {
			run.RunID = fixtureRunID
		}
		return fixtureEqual(actual, typed)
	})
}

func fixturePredicate[T any](predicate func(*pyjson.Object) bool) any {
	return mock.MatchedBy(func(actual T) bool { return predicate(fixtureJSON(actual)) })
}

func requireFixture(t *testing.T, want, got any) {
	t.Helper()
	switch got.(type) {
	case *store.WatcherRun:
		if row, ok := want.(*pyjson.Object); ok {
			want = fixtureAs[store.WatcherRun](row)
		}
	case *store.WatcherMetadata:
		if md, ok := want.(*pyjson.Object); ok {
			want = fixtureAs[store.WatcherMetadata](md)
		}
	}
	if reflect.TypeOf(want) == reflect.TypeOf(got) && reflect.TypeOf(want) != nil &&
		reflect.TypeOf(want).Kind() == reflect.Pointer && reflect.TypeOf(want).Elem().PkgPath() == "github.com/uuta/sushisoup/internal/store" {
		require.Equal(t, pyjson.Repr(fixtureJSON(want)), pyjson.Repr(fixtureJSON(got)))
		return
	}
	if !fixtureEqual(want, got) {
		require.Equal(t, want, got)
	}
}
func mergeObjects(a, b *pyjson.Object) *pyjson.Object {
	out := objectOrEmpty(a).Copy()
	for _, f := range objectOrEmpty(b).Fields {
		out.Set(f.Key, f.Value)
	}
	return out
}

const fixtureRunID = "11111111-1111-4111-8111-111111111177"
