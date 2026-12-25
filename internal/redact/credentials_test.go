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
		{"--token \"a\nb\" --dry-run", `--token "[REDACTED]" --dry-run`},
		{"--token='a\nb'", `--token='[REDACTED]'`},
		{"--private-key \"a\nb\nc\"", `--private-key "[REDACTED]"`},
		{"API_KEY=\"a\nb\" tool", `API_KEY="[REDACTED]" tool`},
		{"export DB_PASSWORD='a\nb'", `export DB_PASSWORD='[REDACTED]'`},
		{"password: \"a\r\n\r\nb\"\r\nnext line", "password: \"[REDACTED]\"\r\nnext line"},
		{"--token \"a \\\"b\nc\\\" d\"", `--token "[REDACTED]"`},
		{`{"password": "a\"b c"}`, `{"password": "[REDACTED]"}`},
		{`{"password":"a"}`, `{"password":"[REDACTED]"}`},
		{`bash -c "tool --token \"part1 part2\""`, `bash -c "tool --token \"[REDACTED]\""`},
		{"bash -c \"tool --token \\\"a\nb\\\"\"", `bash -c "tool --token \"[REDACTED]\""`},
		{`{"command": "tool --token \"a b\" x"}`, `{"command": "tool --token \"[REDACTED]\" x"}`},
		{"bash -c \"tool --token 'a\nb'\"", `bash -c "tool --token '[REDACTED]'"`},
		{"Ran `tool --token \"a\nb\"` in prose", "Ran `tool --token \"[REDACTED]\"` in prose"},
		{`--token $'a\nb c'`, `--token $'[REDACTED]'`},
		{"--token $\"a\nb\"", `--token $"[REDACTED]"`},
		{`--token a\ b`, `--token [REDACTED]`},
		{"--token a\\\nb", `--token [REDACTED]`},
		{`--token a"b c"`, `--token [REDACTED]`},
		{`--token "$P"'b c'`, `--token [REDACTED]`},
		{"--token \\\n  a", "--token \\\n  [REDACTED]"},
		{"--token \\\r\n  \"a\nb\"", "--token \\\r\n  \"[REDACTED]\""},
		{`--secret "$PREFIX b"`, `--secret "[REDACTED]"`},
		{"--secret \"$PREFIX\nb\"", `--secret "[REDACTED]"`},
		{"--token '$a\nb'", `--token '[REDACTED]'`},
		{`--token "$TOKEN"`, `--token "$TOKEN"`},
		{`--token $TOKEN`, `--token $TOKEN`},
		{`--token "${TOKEN}"`, `--token "${TOKEN}"`},
		{`bash -c "tool --token \"$TOKEN\" x"`, `bash -c "tool --token \"$TOKEN\" x"`},
		{`SUSHISOUP_TEST_DATABASE_URL="$SUSHISOUP_TEST_DATABASE_URL"`, `SUSHISOUP_TEST_DATABASE_URL="$SUSHISOUP_TEST_DATABASE_URL"`},
		{"The token count is \"a\nb\"", "The token count is \"a\nb\""},
		{"git commit -m \"Add password field\n\nBody\"", "git commit -m \"Add password field\n\nBody\""},
		{`--token first"]second"}third --dry-run`, `--token [REDACTED] --dry-run`},
		{`--token first\ ]second --dry-run`, `--token [REDACTED] --dry-run`},
		{`--token 'first'}second --dry-run`, `--token [REDACTED] --dry-run`},
		{`bash -c "tool --token literal"; printf "public text"`, `bash -c "tool --token [REDACTED]"; printf "public text"`},
		{`bash -c "tool --token $TOKEN"; printf "public text"`, `bash -c "tool --token $TOKEN"; printf "public text"`},
		{`bash -c "tool --token 'first'second"; printf "public text"`, `bash -c "tool --token [REDACTED]"; printf "public text"`},
		{`--token $'$TOKEN'`, `--token $'[REDACTED]'`},
		{`--token $'${TOKEN}'`, `--token $'[REDACTED]'`},
		{`--token "https://example.test/?sig=first\" second" --dry-run`, `--token "[REDACTED]" --dry-run`},
		{"tool item'public!' --token 'a\nb' --dry-run", `tool item'public!' --token '[REDACTED]' --dry-run`},
		{"tool $'public\\'!' --token 'a\nb' --dry-run", `tool $'public\'!' --token '[REDACTED]' --dry-run`},
		{"It's run as tool --token \"a 'b\nc\" --dry-run", `It's run as tool --token "[REDACTED]" --dry-run`},
		{"It's run as tool --token a\"b 'c\nd\" --dry-run", `It's run as tool --token [REDACTED] --dry-run`},
		{"tool&TOKEN=\"a\nb\" next", `tool&TOKEN="[REDACTED]" next`},
		{"tool&API_KEY=\"a\nb\" next", `tool&API_KEY="[REDACTED]" next`},
		{"https://example.test/?token='a\nb'&view=mobile", `https://example.test/?token='[REDACTED]'&view=mobile`},
		{`https://example.test/?sig=$SIG&x-amz-signature=fixture&view=mobile`, `https://example.test/?sig=$SIG&x-amz-signature=[REDACTED]&view=mobile`},
	} {
		if got := Credentials(tc.source); got != tc.want {
			t.Errorf("credential masking = %q, want %q", got, tc.want)
		}
		if got := Credentials(tc.want); got != tc.want {
			t.Errorf("credential masking was not idempotent: %q, want %q", got, tc.want)
		}
	}
}
