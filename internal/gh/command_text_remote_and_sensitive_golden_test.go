package gh_test

import (
	"encoding/json"
	"testing"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCommandTextRemoteAndSensitiveGolden(t *testing.T) {
	remotes := []string{"https://GitHub.com/o/r.git", "HTTPS://github.com/o/r", "https://github.com:/o/r", "https://github.com:443/o/r", "https://github.com:0/o/r", "https://github.com:٣/o/r", "https://user@github.com/o/r", "https://github.com/o/r?x=1", "https://github.com/o/r#f", "https://github.com/o/r/", "https://github.com/o/%72", "https://github.com/o/\\r", "ssh://Git@github.com/o/r", "git@GitHub.com:o/r", "http://github.com/o/r", "git://github.com/o/r", "https://github.com/o/r\u00a0", "git@github.com:o/r\u3000", "git@github.com:o/r\v", "https://gİthub.com/o/r", "https://[github.com]/o/r", " https://github.com/o/r", "\x01https://github.com/o/r", "https://git\thub.com/o/r", "https://git\r\nhub.com/o/r", "https://github.com/o/r.git.git", "https://github.com/o/.git", "git@github.com:o/.git", "ssh://git@github.com:/o/r", "https://github.com/o/r?", "https://github.com/o/r#"}
	sensitive := []string{"İnstall x", "ınstall x", "ſecurity", "toKen", "security日本", "日本auth", "access\u3000control", "authorization", "requirementsmore", "requirements", "docs/readme.md", "a-security-b", "securityx", "runner日本", "tokenized", "foo_token_bar"}
	raw := readGolden(t, "command_text_remote_and_sensitive_golden_test-1")
	var want []json.RawMessage
	if e := json.Unmarshal([]byte(raw), &want); e != nil {
		t.Fatal(e)
	}
	var wr []*string
	var ws []bool
	json.Unmarshal(want[0], &wr)
	json.Unmarshal(want[1], &ws)
	for i, r := range remotes {
		expected := ""
		if wr[i] != nil {
			expected = *wr[i]
		}
		if got := gh.RemoteRepository(r); got != expected {
			t.Errorf("remote %q Go=%q Python=%q", r, got, expected)
		}
	}
	for i, s := range sensitive {
		if got := reviewprotocol.Sensitive(s); got != ws[i] {
			t.Errorf("sensitive %q Go=%t Python=%t", s, got, ws[i])
		}
	}
}
