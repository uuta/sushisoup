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

func TestCredentialsMasksNamedValues(t *testing.T) {
	for _, tc := range []struct{ name, source, want string }{
		{"double quoted", "tool --token \"a\nb\" --after", `tool --token "[REDACTED]" --after`},
		{"single quoted option assignment", "--token='a\nb'", "--token='[REDACTED]'"},
		{"private key", "--private-key \"a\nb\nc\"", `--private-key "[REDACTED]"`},
		{"environment assignment", "API_KEY=\"a\nb\" tool", `API_KEY="[REDACTED]" tool`},
		{"export", "export DB_PASSWORD='a\nb'", "export DB_PASSWORD='[REDACTED]'"},
		{"colon assignment", "password: \"a\nb\"", `password: "[REDACTED]"`},
		{"CRLF and empty lines", "--password 'a\r\n\r\nb'\r\nNext line", "--password '[REDACTED]'\r\nNext line"},
		{"escaped quotes inside", "--token \"a \\\"b\nc\\\" d\" --after", `--token "[REDACTED]" --after`},
		{"escaped quotes in JSON value", `{"password": "a\"b c"}`, `{"password": "[REDACTED]"}`},
		{"escaped quotes around single line", `bash -c "tool --token \"a b\""`, `bash -c "tool --token \"[REDACTED]\""`},
		{"escaped quotes around several lines", "bash -c \"tool --token \\\"a\nb\\\"\"", `bash -c "tool --token \"[REDACTED]\""`},
		{"embedded command in JSON", `{"command": "tool --token \"a b\" x"}`, `{"command": "tool --token \"[REDACTED]\" x"}`},
		{"escaped quotes at both levels", `bash -c "tool --token \"a \\\"b c\\\" d\" x"`, `bash -c "tool --token \"[REDACTED]\" x"`},
		{"nested single quotes", "bash -c \"tool --token 'a\nb'\"", `bash -c "tool --token '[REDACTED]'"`},
		{"nested single quotes before shell suffix", "bash -c \"tool --token 'first\nsecond'\" && echo \"ready\"", `bash -c "tool --token '[REDACTED]'" && echo "ready"`},
		{"nested escaped quotes before shell suffix", "bash -c \"tool --token \\\"first\nsecond\\\"\" && echo \"ready\"", `bash -c "tool --token \"[REDACTED]\"" && echo "ready"`},
		{"nested variable before shell suffix", `bash -c "tool --token $TOKEN" && echo "ready"`, `bash -c "tool --token $TOKEN" && echo "ready"`},
		{"prose apostrophe before a quoted value", "It's tool --token \"first' tail\nsecond\" --after", `It's tool --token "[REDACTED]" --after`},
		{"Markdown code span", "Run `tool --token \"a\nb\"` next.", "Run `tool --token \"[REDACTED]\"` next."},
		{"ANSI-C quotes", `--token $'a\nb c'`, `--token $'[REDACTED]'`},
		{"variable-shaped ANSI-C literal", `tool --token $'$TOKEN'`, `tool --token $'[REDACTED]'`},
		{"locale quotes", "--token $\"a\nb\"", `--token $"[REDACTED]"`},
		{"escaped space", `--token a\ b --after`, `--token [REDACTED] --after`},
		{"continued bare value", "--token a\\\nb", `--token [REDACTED]`},
		{"joined bare and quoted", `--token a"b c"`, `--token [REDACTED]`},
		{"joined quote starts with brace", "tool --token a\"}first\nsecond\" --after", `tool --token [REDACTED] --after`},
		{"joined bare starts with bracket after escape", `tool --token a\ ]suffix --after`, `tool --token [REDACTED] --after`},
		{"joined bare starts with brace after escape", `tool --token a\ }suffix --after`, `tool --token [REDACTED] --after`},
		{"joined bare starts with bracket after quote", "tool --token \"first\nsecond\"]suffix --after", `tool --token [REDACTED] --after`},
		{"joined bare starts with brace after quote", "tool --token \"first\nsecond\"}suffix --after", `tool --token [REDACTED] --after`},
		{"joined variable and quoted", `--token "$P"'b c'`, `--token [REDACTED]`},
		{"continuation before bare value", "--token \\\n  a", "--token \\\n  [REDACTED]"},
		{"continuation before quoted value", "--token \\\n  \"a\nb\" --after", "--token \\\n  \"[REDACTED]\" --after"},
		{"variable and literal on one line", `--secret "$PREFIX b"`, `--secret "[REDACTED]"`},
		{"variable and literal on two lines", "--secret \"$PREFIX\nb\"", `--secret "[REDACTED]"`},
		{"literal dollar in single quotes", "--token '$a\nb'", `--token '[REDACTED]'`},
		{"adjacent JSON delimiters", `[{"password":"a","token":"b"}]`, `[{"password":"[REDACTED]","token":"[REDACTED]"}]`},
		{"JSON suffix after multiline value", "{\"password\":\"a\nb\",\"exit\":0}", `{"password":"[REDACTED]","exit":0}`},
		{"bare credential at end of embedded JSON command", `{"command":"tool --token a","exit":0}`, `{"command":"tool --token [REDACTED]","exit":0}`},
		{"named value contains a token query", "tool --token \"first?token=inner\\\"tail marker-one\nmarker-two\" --after", `tool --token "[REDACTED]" --after`},
		{"named value contains a signature query", "tool --token \"first?sig=inner\\\"tail marker-one\nmarker-two\" --after", `tool --token "[REDACTED]" --after`},
		{"standalone query before named value", `https://example.test/?token=a&sig=b&view=mobile --token c`, `https://example.test/?token=[REDACTED]&sig=[REDACTED]&view=mobile --token [REDACTED]`},
		{"bare credential begins with bracket", `--token ]a`, `--token [REDACTED]`},
		{"quoted variable", `--token "$TOKEN"`, `--token "$TOKEN"`},
		{"bare variable", `--token $TOKEN`, `--token $TOKEN`},
		{"braced variable", `--token "${TOKEN}"`, `--token "${TOKEN}"`},
		{"escaped quoted variable", `bash -c "tool --token \"$TOKEN\" x"`, `bash -c "tool --token \"$TOKEN\" x"`},
		{"assignment from variable", `SUSHISOUP_TEST_DATABASE_URL="$SUSHISOUP_TEST_DATABASE_URL"`, `SUSHISOUP_TEST_DATABASE_URL="$SUSHISOUP_TEST_DATABASE_URL"`},
		{"token in prose", "The token count is \"a\nb\"", "The token count is \"a\nb\""},
		{"password in prose", "git commit -m \"Add password field\n\nBody\"", "git commit -m \"Add password field\n\nBody\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Credentials(tc.source)
			if got != tc.want {
				t.Fatalf("Credentials() = %q, want %q", got, tc.want)
			}
			if again := Credentials(got); again != got {
				t.Fatalf("second Credentials() = %q, want %q", again, got)
			}
		})
	}
}
