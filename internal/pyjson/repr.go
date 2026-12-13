package pyjson

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"strings"

	"github.com/uuta/sushisoup/internal/pytext"
)

// Str is Python str(value); nested strings inside a container use repr.
func Str(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return Repr(value)
}
func Repr(value any) string {
	switch v := value.(type) {
	case nil:
		return "None"
	case string:
		return pytext.Repr(v)
	case bool:
		if v {
			return "True"
		}
		return "False"
	case *big.Int:
		if v == nil {
			return "None"
		}
		return v.String()
	case float64:
		return Float(v)
	case json.Number:
		n, err := number(string(v))
		if err == nil {
			return Repr(n)
		}
	case *Object:
		if v == nil {
			return "None"
		}
		parts := make([]string, 0, len(v.Fields))
		for _, f := range v.Fields {
			parts = append(parts, pytext.Repr(f.Key)+": "+Repr(f.Value))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	r := reflect.ValueOf(value)
	if r.IsValid() && (r.Kind() == reflect.Slice || r.Kind() == reflect.Array) {
		parts := make([]string, r.Len())
		for i := range parts {
			parts[i] = Repr(r.Index(i).Interface())
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprint(value)
}
