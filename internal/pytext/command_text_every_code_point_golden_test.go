package pytext_test

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCommandTextEveryCodePointGolden(t *testing.T) {
	letters := pyjson.O()
	for cp := 0; cp < 0x110000; cp++ {
		r := rune(cp)
		fold := reviewprotocol.CaseLetter(r)
		if fold >= 'a' && fold <= 'z' {
			letters.Set(strconv.Itoa(cp), string(fold))
		}
	}
	assertCharacterTableGolden(t, "command_text_every_code_point_golden_test-1", pyjson.O("letters", letters))
}

// Reconstruct the original Python stdout, including its base64 tables, object
// insertion order, ASCII escaping, default JSON spacing and trailing newline.
func assertCharacterTableGolden(t *testing.T, name string, extra *pyjson.Object) {
	t.Helper()
	word, space := make([]byte, 0x110000), make([]byte, 0x110000)
	for cp := range word {
		if pytext.Word(rune(cp)) {
			word[cp] = 1
		}
		if pytext.Space(rune(cp)) {
			space[cp] = 1
		}
	}
	result := pyjson.O("word", base64.StdEncoding.EncodeToString(word), "space", base64.StdEncoding.EncodeToString(space))
	for _, field := range extra.Fields {
		result.Set(field.Key, field.Value)
	}
	raw, err := pyjson.Encode(result, pyjson.ASCII)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "python-golden", name+".sha256"))
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprintf("%x", sha256.Sum256(append(raw, '\n')))
	if got != strings.TrimSpace(string(want)) {
		t.Fatalf("%s: complete code-point table SHA-256 = %s, want %s", name, got, want)
	}
}
