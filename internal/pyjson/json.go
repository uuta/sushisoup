// Package pyjson implements the JSON value and serialization semantics used by
// Python's persisted review contract. Objects retain insertion order and JSON
// integers never pass through float64.
package pyjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

var ErrUTF8 = errors.New("invalid UTF-8")
var ErrSurrogate = errors.New("unpaired Unicode surrogate")

type Field struct {
	Key   string
	Value any
}
type Object struct{ Fields []Field }

func O(pairs ...any) *Object {
	o := &Object{}
	for i := 0; i < len(pairs); i += 2 {
		o.Set(pairs[i].(string), pairs[i+1])
	}
	return o
}
func (o *Object) Get(key string) any { v, _ := o.Lookup(key); return v }
func (o *Object) Lookup(key string) (any, bool) {
	if o != nil {
		for _, f := range o.Fields {
			if f.Key == key {
				return f.Value, true
			}
		}
	}
	return nil, false
}
func (o *Object) Set(key string, value any) {
	for i := range o.Fields {
		if o.Fields[i].Key == key {
			o.Fields[i].Value = value
			return
		}
	}
	o.Fields = append(o.Fields, Field{key, value})
}
func (o *Object) Delete(key string) {
	for i := range o.Fields {
		if o.Fields[i].Key == key {
			o.Fields = append(o.Fields[:i], o.Fields[i+1:]...)
			return
		}
	}
}
func (o *Object) Keys() []string {
	keys := make([]string, 0, len(o.Fields))
	for _, f := range o.Fields {
		keys = append(keys, f.Key)
	}
	return keys
}
func (o *Object) Copy() *Object {
	if o == nil {
		return nil
	}
	return &Object{append([]Field(nil), o.Fields...)}
}

// Decode rejects invalid byte encodings before encoding/json can replace them.
// The supported subset deliberately rejects unpaired surrogate escapes too.
func Decode(raw []byte) (any, error) {
	return DecodeWithOptions(raw, DecodeOptions{})
}

// DecodeOptions keeps the permissive Engineer evidence decoder separate from
// the strict review protocol decoder.
type DecodeOptions struct {
	Evidence            bool
	RejectDuplicateKeys bool
	MaxIntegerDigits    int
	MaxValues           int
	MaxDepth            int
}

func DecodeWithOptions(raw []byte, options DecodeOptions) (any, error) {
	original := raw
	special := map[int64]float64{}
	if options.Evidence {
		raw, special = evidenceTokens(raw)
	}
	if !options.Evidence && !utf8.Valid(raw) {
		return nil, ErrUTF8
	}
	if err := checkSurrogates(raw); !options.Evidence && err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	remaining := options.MaxValues
	v, err := readOptions(d, options, special, original, &remaining, 0)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		if err == nil {
			err = errors.New("extra JSON data")
		}
		return nil, err
	}
	return v, nil
}
func readOptions(d *json.Decoder, options DecodeOptions, special map[int64]float64, raw []byte, remaining *int, depth int) (any, error) {
	if options.MaxValues > 0 {
		if *remaining == 0 {
			return nil, errors.New("JSON value limit exceeded")
		}
		(*remaining)--
	}
	if options.MaxDepth > 0 && depth > options.MaxDepth {
		return nil, errors.New("JSON depth limit exceeded")
	}
	start := d.InputOffset()
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch x := t.(type) {
	case json.Delim:
		switch x {
		case '{':
			o := O()
			for d.More() {
				keyStart := d.InputOffset()
				key, err := d.Token()
				if err != nil {
					return nil, err
				}
				keyEnd := d.InputOffset()
				name, ok := key.(string)
				if !ok {
					return nil, errors.New("non-string object key")
				}
				if options.RejectDuplicateKeys {
					if _, found := o.Lookup(name); found {
						return nil, errors.New("duplicate JSON object key")
					}
				}
				v, err := readOptions(d, options, special, raw, remaining, depth+1)
				if err != nil {
					return nil, err
				}
				if options.Evidence && invalidEvidenceString(raw[keyStart:keyEnd], false) {
					name += string([]byte{0xff})
				}
				o.Set(name, v)
			}
			_, err := d.Token()
			return o, err
		case '[':
			a := []any{}
			for d.More() {
				v, err := readOptions(d, options, special, raw, remaining, depth+1)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := d.Token()
			return a, err
		}
		return nil, errors.New("unexpected JSON delimiter")
	case json.Number:
		if n, ok := special[d.InputOffset()]; ok {
			return n, nil
		}
		text := string(x)
		if options.MaxIntegerDigits > 0 && !strings.ContainsAny(text, ".eE") && len(strings.TrimPrefix(text, "-")) > options.MaxIntegerDigits {
			return nil, errors.New("integer exceeds Python digit limit")
		}
		if options.Evidence && strings.ContainsAny(text, ".eE") {
			n, e := strconv.ParseFloat(text, 64)
			if e != nil && !math.IsInf(n, 0) {
				return nil, e
			}
			return n, nil
		}
		return number(text)
	case string:
		if options.Evidence && invalidEvidenceString(raw[start:d.InputOffset()], true) {
			return x + string([]byte{0xff}), nil
		}
		return x, nil
	default:
		return x, nil
	}
}
func number(s string) (any, error) {
	if strings.ContainsAny(s, ".eE") {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsInf(v, 0) || math.IsNaN(v) {
			return nil, fmt.Errorf("invalid JSON float %q", s)
		}
		return v, nil
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return nil, fmt.Errorf("invalid JSON integer %q", s)
	}
	return n, nil
}
func checkSurrogates(raw []byte) error {
	in := false
	for i := 0; i < len(raw); i++ {
		if raw[i] == '"' {
			in = !in
			continue
		}
		if !in || raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw) || raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return errors.New("truncated Unicode escape")
		}
		n, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if err != nil {
			return err
		}
		i += 4
		if n >= 0xdc00 && n <= 0xdfff {
			return ErrSurrogate
		}
		if n >= 0xd800 && n <= 0xdbff {
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return ErrSurrogate
			}
			low, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return ErrSurrogate
			}
			i += 6
		}
	}
	return nil
}

type Mode int

const (
	Canonical     Mode = iota // sorted keys; compact; ensure_ascii=False
	ASCII                     // json.dumps(value)
	Unicode                   // json.dumps(value, ensure_ascii=False)
	Indent                    // json.dumps(value, ensure_ascii=False, indent=2)
	ASCIIIndent               // json.dumps(value, indent=2)
	SortedUnicode             // json.dumps(value, ensure_ascii=False, sort_keys=True)
	CompactASCII              // json.dumps(value, separators=(",", ":"))
)

func Encode(value any, mode Mode) ([]byte, error) {
	var b bytes.Buffer
	if err := write(&b, value, mode, 0); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
func write(b *bytes.Buffer, value any, mode Mode, depth int) error {
	fullMode := mode
	allowFinite := mode&256 != 0
	mode &= 255
	if value == nil {
		b.WriteString("null")
		return nil
	}
	switch v := value.(type) {
	case string:
		return stringJSON(b, v, (mode == ASCII || mode == ASCIIIndent || mode == CompactASCII))
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
		return nil
	case *big.Int:
		if v == nil {
			b.WriteString("null")
		} else {
			b.WriteString(v.String())
		}
		return nil
	case json.Number:
		n, err := number(string(v))
		if err != nil {
			return err
		}
		return write(b, n, fullMode, depth)
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			if !allowFinite {
				return errors.New("non-finite JSON float")
			}
			if math.IsNaN(v) {
				b.WriteString("NaN")
			} else if math.IsInf(v, 1) {
				b.WriteString("Infinity")
			} else {
				b.WriteString("-Infinity")
			}
			return nil
		}
		b.WriteString(Float(v))
		return nil
	case float32:
		return write(b, float64(v), fullMode, depth)
	case *Object:
		if v == nil {
			b.WriteString("null")
			return nil
		}
		fields := append([]Field(nil), v.Fields...)
		if mode == Canonical || mode == SortedUnicode {
			sort.Slice(fields, func(i, j int) bool { return fields[i].Key < fields[j].Key })
		}
		b.WriteByte('{')
		for i, f := range fields {
			separator(b, mode, depth+1, i)
			if err := stringJSON(b, f.Key, (mode == ASCII || mode == ASCIIIndent || mode == CompactASCII)); err != nil {
				return err
			}
			b.WriteByte(':')
			if mode != Canonical && mode != CompactASCII {
				b.WriteByte(' ')
			}
			if err := write(b, f.Value, fullMode, depth+1); err != nil {
				return err
			}
		}
		closing(b, mode, depth, len(fields))
		b.WriteByte('}')
		return nil
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		o := O()
		for _, key := range keys {
			o.Set(key, v[key])
		}
		return write(b, o, fullMode, depth)
	}
	r := reflect.ValueOf(value)
	switch r.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString(strconv.FormatInt(r.Int(), 10))
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString(strconv.FormatUint(r.Uint(), 10))
		return nil
	case reflect.Array, reflect.Slice:
		b.WriteByte('[')
		for i := 0; i < r.Len(); i++ {
			separator(b, mode, depth+1, i)
			if err := write(b, r.Index(i).Interface(), fullMode, depth+1); err != nil {
				return err
			}
		}
		closing(b, mode, depth, r.Len())
		b.WriteByte(']')
		return nil
	}
	return fmt.Errorf("unsupported JSON type %T", value)
}
func separator(b *bytes.Buffer, mode Mode, depth, index int) {
	if index > 0 {
		b.WriteByte(',')
		if mode == ASCII || mode == Unicode || mode == SortedUnicode {
			b.WriteByte(' ')
		}
	}
	if mode == Indent || mode == ASCIIIndent {
		b.WriteByte('\n')
		b.WriteString(strings.Repeat("  ", depth))
	}
}
func closing(b *bytes.Buffer, mode Mode, depth, count int) {
	if (mode == Indent || mode == ASCIIIndent) && count > 0 {
		b.WriteByte('\n')
		b.WriteString(strings.Repeat("  ", depth))
	}
}
func stringJSON(b *bytes.Buffer, s string, ascii bool) error {
	if !utf8.ValidString(s) {
		return ErrUTF8
	}
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || ascii && r > 0x7e {
				if r > 0xffff {
					r -= 0x10000
					fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
				} else {
					fmt.Fprintf(b, `\u%04x`, r)
				}
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return nil
}

// Float uses Python repr's fixed/scientific notation thresholds and retains
// floating-point type, including an integral value and signed zero.
func Float(v float64) string {
	s := strconv.FormatFloat(v, 'e', -1, 64)
	at := strings.LastIndexByte(s, 'e')
	exponent, _ := strconv.Atoi(s[at+1:])
	if exponent >= -4 && exponent < 16 {
		s = strconv.FormatFloat(v, 'f', -1, 64)
		if !strings.ContainsRune(s, '.') {
			s += ".0"
		}
	}
	return s
}

// Equal follows Python numeric equality (including bool), while ignoring object
// key order and preserving array order. Integer/float comparisons are exact.
func Equal(a, b any) bool {
	a = equalValue(a)
	b = equalValue(b)
	if x, ok := numeric(a); ok {
		y, other := numeric(b)
		return other && x.Cmp(y) == 0
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case *Object:
		y, ok := b.(*Object)
		if !ok || len(x.Fields) != len(y.Fields) {
			return false
		}
		for _, f := range x.Fields {
			v, ok := y.Lookup(f.Key)
			if !ok || !Equal(f.Value, v) {
				return false
			}
		}
		return true
	case []any:
		return equalArrays(reflect.ValueOf(x), reflect.ValueOf(b))
	}
	r := reflect.ValueOf(a)
	if r.IsValid() && (r.Kind() == reflect.Slice || r.Kind() == reflect.Array) {
		return equalArrays(r, reflect.ValueOf(b))
	}
	return false
}
func equalValue(v any) any {
	switch x := v.(type) {
	case *Object:
		if x == nil {
			return nil
		}
	case *big.Int:
		if x == nil {
			return nil
		}
	case map[string]any:
		o := O()
		for k, v := range x {
			o.Set(k, v)
		}
		return o
	}
	return v
}
func equalArrays(a, b reflect.Value) bool {
	if !b.IsValid() || (b.Kind() != reflect.Slice && b.Kind() != reflect.Array) || a.Len() != b.Len() {
		return false
	}
	for i := 0; i < a.Len(); i++ {
		if !Equal(a.Index(i).Interface(), b.Index(i).Interface()) {
			return false
		}
	}
	return true
}
func numeric(v any) (*big.Rat, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return big.NewRat(1, 1), true
		}
		return big.NewRat(0, 1), true
	case *big.Int:
		return new(big.Rat).SetInt(x), true
	case float64:
		r := new(big.Rat).SetFloat64(x)
		return r, r != nil
	case json.Number:
		n, e := number(string(x))
		if e != nil {
			return nil, false
		}
		return numeric(n)
	}
	r := reflect.ValueOf(v)
	if r.IsValid() {
		switch r.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return new(big.Rat).SetInt64(r.Int()), true
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return new(big.Rat).SetInt(new(big.Int).SetUint64(r.Uint())), true
		}
	}
	return nil, false
}
