// Package pyuuid implements the UUID spelling and v5 identities in the Python
// finite-run contract, without adding a UUID dependency.
package pyuuid

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"
)

func Parse(s string) (string, error) {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "urn:", ""), "uuid:", "")
	s = strings.ReplaceAll(strings.Trim(s, "{}"), "-", "")
	bad := func() (string, error) { return "", errors.New("badly formed hexadecimal UUID string") }
	if utf8.RuneCountInString(s) != 32 {
		return bad()
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "+")
	prefix := strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")
	if prefix {
		s = s[2:]
		s = strings.TrimPrefix(s, "_")
	}
	var b strings.Builder
	previous := false
	for _, r := range s {
		if r == '_' {
			if !previous {
				return bad()
			}
			previous = false
			continue
		}
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F' {
			b.WriteRune(r)
		} else {
			n := -1
			for _, span := range unicode.Digit.R16 {
				if r >= rune(span.Lo) && r <= rune(span.Hi) && (r-rune(span.Lo))%rune(span.Stride) == 0 {
					n = int((r-rune(span.Lo))/rune(span.Stride)) % 10
					break
				}
			}
			if n < 0 {
				for _, span := range unicode.Digit.R32 {
					if r >= rune(span.Lo) && r <= rune(span.Hi) && (r-rune(span.Lo))%rune(span.Stride) == 0 {
						n = int((r-rune(span.Lo))/rune(span.Stride)) % 10
						break
					}
				}
			}
			if n < 0 {
				return bad()
			}
			b.WriteByte(byte('0' + n))
		}
		previous = true
	}
	if !previous {
		return bad()
	}
	n, ok := new(big.Int).SetString(b.String(), 16)
	if !ok || n.BitLen() > 128 {
		return bad()
	}
	var raw [16]byte
	n.FillBytes(raw[:])
	return format(raw[:]), nil
}
func format(raw []byte) string {
	s := hex.EncodeToString(raw)
	return fmt.Sprintf("%s-%s-%s-%s-%s", s[:8], s[8:12], s[12:16], s[16:20], s[20:])
}
func V5(namespace, name string) (string, error) {
	normal, err := Parse(namespace)
	if err != nil {
		return "", err
	}
	raw, _ := hex.DecodeString(strings.ReplaceAll(normal, "-", ""))
	h := sha1.New()
	h.Write(raw)
	h.Write([]byte(name))
	sum := h.Sum(nil)[:16]
	sum[6] = sum[6]&15 | 80
	sum[8] = sum[8]&63 | 128
	return format(sum), nil
}
