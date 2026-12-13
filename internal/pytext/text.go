// Package pytext centralizes the Python text semantics used by review identity,
// request validation and protocol boundaries.
package pytext

import (
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// Word follows Python's Unicode 16 membership, even with Go's newer tables.
func Word(r rune) bool {
	return r == '_' || (unicode.IsLetter(r) || unicode.IsNumber(r)) && !unicode.Is(python16NonWords, r)
}
func Space(r rune) bool     { return r >= 0x1c && r <= 0x1f || unicode.IsSpace(r) }
func Strip(s string) string { return strings.TrimFunc(s, Space) }
func Fold(s string) string {
	// Cherokee's stable casefold is uppercase. x/text v0.24 folds these
	// existing characters to lowercase; restore the Unicode/Python mapping.
	return strings.Map(func(r rune) rune {
		if r >= 0xab70 && r <= 0xabbf {
			return r - 0x97d0
		}
		if r >= 0x13f8 && r <= 0x13fd {
			return r - 8
		}
		return r
	}, cases.Fold().String(s))
}
func Lower(s string) string { return cases.Lower(language.Und).String(s) }
func ByteSpace(b byte) bool { return b == ' ' || b >= '\t' && b <= '\r' }
func StripBytes(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && ByteSpace(b[start]) {
		start++
	}
	for end > start && ByteSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

// Repr is Python's str repr, used for execution-bound paths in prompts.
func Repr(s string) string {
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r == rune(quote) {
				b.WriteByte('\\')
				b.WriteRune(r)
			} else if unicode.IsPrint(r) {
				b.WriteRune(r)
			} else if r <= 0xff {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else if r <= 0xffff {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		}
	}
	b.WriteByte(quote)
	return b.String()
}
