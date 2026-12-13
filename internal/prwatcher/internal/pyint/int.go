// Package pyint implements the Python integer conversions used by PR watcher commands.
package pyint

import (
	"math"
	"math/big"
	"strings"
	"unicode"

	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// Go ships Unicode 17; the shared word predicate pins membership to Python 16.
func Decimal(r rune) bool { return unicode.Is(unicode.Nd, r) && pytext.Word(r) }

// String implements int() for decoded JSON scalars. OverflowError escapes
// the Python TypeError/ValueError handlers in Actions association as well.
func String(v any) (string, error) {
	switch x := v.(type) {
	case *big.Int:
		return x.String(), nil
	case bool:
		if x {
			return "1", nil
		}
		return "0", nil
	case float64:
		if math.IsInf(x, 0) {
			return "", reviewprotocol.NewError(reviewprotocol.ClassOverflowError, "cannot convert float infinity to integer")
		}
		if math.IsNaN(x) {
			return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "cannot convert float NaN to integer")
		}
		n, _ := new(big.Float).SetFloat64(x).Int(nil)
		return n.String(), nil
	case string:
		s := []rune(pytext.Strip(x))
		var b strings.Builder
		prevDigit := false
		digits := 0
		for i, r := range s {
			if i == 0 && (r == '+' || r == '-') {
				b.WriteRune(r)
				continue
			}
			if r == '_' && prevDigit && i+1 < len(s) && Decimal(s[i+1]) {
				prevDigit = false
				continue
			}
			if !Decimal(r) {
				return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "invalid literal for int()")
			}
			digit := -1
			for _, range16 := range unicode.Nd.R16 {
				if uint32(r) >= uint32(range16.Lo) && uint32(r) <= uint32(range16.Hi) && (uint32(r)-uint32(range16.Lo))%uint32(range16.Stride) == 0 {
					digit = int((uint32(r)-uint32(range16.Lo))/uint32(range16.Stride)) % 10
					break
				}
			}
			if digit < 0 {
				for _, range32 := range unicode.Nd.R32 {
					if uint32(r) >= range32.Lo && uint32(r) <= range32.Hi && (uint32(r)-range32.Lo)%range32.Stride == 0 {
						digit = int((uint32(r)-range32.Lo)/range32.Stride) % 10
						break
					}
				}
			}
			b.WriteByte(byte('0' + digit))
			digits++
			prevDigit = true
		}
		if digits > 4300 {
			return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "integer exceeds Python digit limit")
		}
		n, ok := new(big.Int).SetString(b.String(), 10)
		if !ok {
			return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "invalid literal for int()")
		}
		return n.String(), nil
	default:
		return "", reviewprotocol.NewError(reviewprotocol.ClassTypeError, "int() argument must be a string or a number")
	}
}
