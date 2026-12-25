package redact

import "testing"

func TestCredentials(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{`env -i HOME="$HOME" SUSHISOUP_TEST_DATABASE_URL="$SUSHISOUP_TEST_DATABASE_URL" go test ./...`, `env -i HOME="$HOME" SUSHISOUP_TEST_DATABASE_URL="$SUSHISOUP_TEST_DATABASE_URL" go test ./...`},
		{`PGPASSWORD='literal password' psql`, `PGPASSWORD='[REDACTED]' psql`},
		{`--token "literal token" --dry-run`, `--token "[REDACTED]" --dry-run`},
		{`**Password:** literal diagnostic`, `**Password:** [REDACTED] diagnostic`},
		{`{"password":"diagnostic value"}`, `{"password":"[REDACTED]"}`},
		{`'Authorization: Basic bm90LWEtY3JlZGVudGlhbA=='`, `'Authorization: Basic [REDACTED]'`},
		{`'Authorization: Bearer fixture-access'`, `'Authorization: Bearer [REDACTED]'`},
		{`[preview](https://fixture:credential@example.test/screenshot?sig=credential&view=mobile)`, `[preview](https://[REDACTED]@example.test/screenshot?sig=[REDACTED]&view=mobile)`},
		{`![preview](https://example.test/screenshot?key=desktop&token=fixture-access&api_key=fixture-api-key)`, `![preview](https://example.test/screenshot?key=desktop&token=[REDACTED]&api_key=[REDACTED])`},
		{`https://example.test/screenshot?key=ghp_111111111111111111111111`, `https://example.test/screenshot?key=[REDACTED]`},
		{`reported ghp_111111111111111111111111`, `reported [REDACTED]`},
	} {
		if got := Credentials(tc.source); got != tc.want {
			t.Errorf("credential masking = %q, want %q", got, tc.want)
		}
		if got := Credentials(tc.want); got != tc.want {
			t.Errorf("credential masking was not idempotent: %q, want %q", got, tc.want)
		}
	}
}
