package pyshlex

import "testing"

func TestQuote(t *testing.T) {
	for _, tc := range []struct{ input, want string }{{"", "''"}, {"/tmp/source.zsh", "/tmp/source.zsh"}, {"日本語", "'日本語'"}, {"a b", "'a b'"}, {"a'b", "'a'\"'\"'b'"}} {
		if got := Quote(tc.input); got != tc.want {
			t.Errorf("%q => %q want %q", tc.input, got, tc.want)
		}
	}
}
