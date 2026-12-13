package prwatcher

import (
	"math/big"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
)

// RE2 only finds candidates. Python word boundaries and the known-token ASCII
// lookarounds are checked by hand. Python IGNORECASE also folds dotted/dotless I.
const pythonSpace = `[\t\n\r\f\v\x{1c}-\x{1f}\x{85}\p{Z}]`

var sensitiveRE = regexp.MustCompile(`(?i)((?:token|secret|password|passwd|ap[iıİ][_ -]?key|author[iıİ]zat[iıİ]on))(` + pythonSpace + `*[:=]` + pythonSpace + `*)([^` + `\t\n\r\f\v\x{1c}-\x{1f}\x{85}\p{Z},;]+)`)
var bearerRE = regexp.MustCompile(`(?i)bearer` + pythonSpace + `+[A-Za-zıİ0-9._~+\-/=]+`)
var urlSecretRE = regexp.MustCompile(`(?i)([?&](?:token|secret|key|password|s[iıİ]gnature|s[iıİ]g)=)[^&#\t\n\r\f\v\x{1c}-\x{1f}\x{85}\p{Z}]+`)
var knownSecretRE = regexp.MustCompile(`(?:github_pat_[A-Za-z0-9_]{20,}|gh[pousr]_[A-Za-z0-9_]{20,}|sk-[A-Za-z0-9_-]{20,}|AKIA[0-9A-Z]{16})`)

func word(r rune) bool { return pytext.Word(r) }
func asciiAlnum(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
}
func before(s string, i int) rune {
	if i == 0 {
		return 0
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}
func after(s string, i int) rune {
	if i == len(s) {
		return 0
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}
func substitute(s string, re *regexp.Regexp, replace func([]int) (string, bool)) string {
	var b strings.Builder
	end := 0
	// A rejected boundary must advance only past the candidate's first rune:
	// Python may still find a valid match nested inside that rejected candidate.
	for search := 0; search < len(s); {
		m := re.FindStringSubmatchIndex(s[search:])
		if m == nil {
			break
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += search
			}
		}
		replacement, ok := replace(m)
		if !ok {
			_, size := utf8.DecodeRuneInString(s[m[0]:])
			search = m[0] + size
			continue
		}
		b.WriteString(s[end:m[0]])
		b.WriteString(replacement)
		end = m[1]
		search = end
	}
	b.WriteString(s[end:])
	return b.String()
}
func RedactFailureText(v any) string { return redactText(v, 500) }
func redactText(v any, maximum int) string {
	s := pytext.Strip(strings.ReplaceAll(text(v), "\x00", ""))
	s = substitute(s, sensitiveRE, func(m []int) (string, bool) {
		return s[m[2]:m[5]] + "[REDACTED]", !word(before(s, m[0])) && !word(after(s, m[3]))
	})
	s = substitute(s, bearerRE, func(m []int) (string, bool) { return "Bearer [REDACTED]", !word(before(s, m[0])) })
	s = substitute(s, urlSecretRE, func(m []int) (string, bool) { return s[m[2]:m[3]] + "[REDACTED]", true })
	s = substitute(s, knownSecretRE, func(m []int) (string, bool) {
		return "[REDACTED]", !asciiAlnum(before(s, m[0])) && !asciiAlnum(after(s, m[1]))
	})
	runes := []rune(s)
	if len(runes) > maximum {
		return string(runes[:maximum]) + "…"
	}
	return s
}
func RedactFailureEvidence(items []*pyjson.Object) []*pyjson.Object {
	out := make([]*pyjson.Object, 0, min(8, len(items)))
	for _, item := range items[:min(8, len(items))] {
		o := pyjson.O()
		for _, f := range item.Fields {
			v := f.Value
			keep := v == nil
			switch v.(type) {
			case *big.Int:
				keep = true
			}
			if v != nil {
				switch reflect.TypeOf(v).Kind() {
				case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
					keep = true
				}
			}
			if !keep {
				v = RedactFailureText(v)
			}
			o.Set(f.Key, v)
		}
		out = append(out, o)
	}
	return out
}
