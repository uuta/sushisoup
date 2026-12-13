package pytext

import "testing"

func TestPythonText(t *testing.T) {
	if Strip("\x1c\x1d\x1e\x1f\u0085\u00a0\u3000value\u3000\x1f") != "value" {
		t.Error("Python strip whitespace")
	}
	if string(StripBytes([]byte(" \t\n\v\f\r\x1cvalue\x1c\r\n"))) != "\x1cvalue\x1c" {
		t.Error("bytes.strip must stay ASCII")
	}
	if Fold("Straße ﬁle İ Σ") != "strasse file i\u0307 σ" {
		t.Error("full casefold")
	}
	if Fold("\u13a0\uab70\u13f0\u13f8") != "\u13a0\u13a0\u13f0\u13f0" {
		t.Error("Cherokee must fold to uppercase")
	}
	if Lower("HİGH") != "hi\u0307gh" {
		t.Error("lower must not promote dotted-I severity")
	}
	if Lower("ΟΣ") != "ος" {
		t.Error("contextual final sigma")
	}
	for _, r := range []rune{'a', '本', '٣', '²', '_'} {
		if !Word(r) {
			t.Errorf("word rune: %U", r)
		}
	}
	for _, r := range []rune{'-', '\u0301', '\u00a0', '\u3000', '\u0c5c', '\u0cdc', '\U000323b0'} {
		if Word(r) {
			t.Errorf("non-word rune: %U", r)
		}
	}
}
func TestRepr(t *testing.T) {
	for _, tc := range []struct{ input, want string }{{"path/file", "'path/file'"}, {"it's", `"it's"`}, {"a'\"b", `'a\'"b'`}, {"\x00\x1c\x7f\u00a0\u2028\n\r\t", "'\\x00\\x1c\\x7f\\xa0\\u2028\\n\\r\\t'"}, {"日本😀", "'日本😀'"}} {
		if got := Repr(tc.input); got != tc.want {
			t.Errorf("repr(%q): want %s got %s", tc.input, tc.want, got)
		}
	}
}
