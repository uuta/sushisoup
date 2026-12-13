package pyjson

import (
	"encoding/json"
	"math/big"
	"reflect"
)

// Truthy implements Python truth testing for decoded JSON values.
func Truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case *Object:
		return v != nil && len(v.Fields) > 0
	case json.Number:
		n, ok := new(big.Float).SetString(string(v))
		return !ok || n.Sign() != 0
	case *big.Int:
		return v != nil && v.Sign() != 0
	case float64:
		return v != 0
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Array, reflect.Slice, reflect.Map:
		return value.Len() != 0
	case reflect.Int, reflect.Int64:
		return value.Int() != 0
	}
	return true
}
