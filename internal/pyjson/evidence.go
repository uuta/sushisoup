package pyjson

import (
	"math"
	"strings"
	"unicode/utf8"
)

// EncodeEvidence permits Python's non-finite JSON tokens. Only Engineer
// evidence/hashes use it; normal review documents remain strict.
func EncodeEvidence(value any, mode Mode) ([]byte, error) { return Encode(value, mode|256) }

// Replace non-finite tokens by same-length JSON numbers so Decoder offsets
// still identify their original tokens. Quoted strings are never rewritten.
func evidenceTokens(raw []byte) ([]byte, map[int64]float64) {
	copy := append([]byte(nil), raw...)
	special := map[int64]float64{}
	in, escape := false, false
	for i := 0; i < len(raw); i++ {
		if in {
			if escape {
				escape = false
			} else if raw[i] == '\\' {
				escape = true
			} else if raw[i] == '"' {
				in = false
			}
			continue
		}
		if raw[i] == '"' {
			in = true
			continue
		}
		for _, token := range []struct {
			text, replacement string
			value             float64
		}{{"NaN", "0.0", math.NaN()}, {"Infinity", "0.000000", math.Inf(1)}, {"-Infinity", "-0.000000", math.Inf(-1)}} {
			if i+len(token.text) <= len(raw) && string(raw[i:i+len(token.text)]) == token.text && evidenceValueBoundary(raw, i, i+len(token.text)) {
				copySlice := copy[i : i+len(token.text)]
				for j := range copySlice {
					copySlice[j] = token.replacement[j]
				}
				special[int64(i+len(token.text))] = token.value
				i += len(token.text) - 1
				break
			}
		}
	}
	return copy, special
}

// A replacement must not turn malformed input such as NaN1 into a number.
func evidenceValueBoundary(raw []byte, start, end int) bool {
	before := start == 0 || strings.IndexByte(" \t\r\n[:,", raw[start-1]) >= 0
	after := end == len(raw) || strings.IndexByte(" \t\r\n]},", raw[end]) >= 0
	return before && after
}

func invalidEvidenceString(raw []byte, _ bool) bool {
	// Token slices may begin with whitespace, a comma or a colon.
	start := 0
	for start < len(raw) && raw[start] != '"' {
		start++
	}
	if start == len(raw) {
		return false
	}
	return !utf8.Valid(raw[start:]) || checkSurrogates(raw[start:]) != nil
}
