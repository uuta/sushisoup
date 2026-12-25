package redact

import (
	"slices"
	"testing"
)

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
		{`curl --user bob:pw https://x.dev/a`, `curl --user bob:[REDACTED] https://x.dev/a`},
		{`curl --user=bob:pw`, `curl --user=bob:[REDACTED]`},
		{`curl -u bob:pw`, `curl -u bob:[REDACTED]`},
		{`curl -ubob:pw`, `curl -ubob:[REDACTED]`},
		{`curl -sSu bob:pw`, `curl -sSu bob:[REDACTED]`},
		{`curl -u 'bob:p w' …`, `curl -u 'bob:[REDACTED]' …`},
		{`curl -u "bob:p w" …`, `curl -u "bob:[REDACTED]" …`},
		{`curl -u bob:'p w' …`, `curl -u bob:'[REDACTED]' …`},
		{`curl --proxy-user bob:pw`, `curl --proxy-user bob:[REDACTED]`},
		{`curl --proxy-user=bob:pw`, `curl --proxy-user=bob:[REDACTED]`},
		{`curl -U bob:pw`, `curl -U bob:[REDACTED]`},
		{"curl -s https://x.dev \\\n  -u bob:pw", "curl -s https://x.dev \\\n  -u bob:[REDACTED]"},
		{`cd a && curl -u bob:pw …`, `cd a && curl -u bob:[REDACTED] …`},
		{`rtk proxy curl -u bob:pw …`, `rtk proxy curl -u bob:[REDACTED] …`},
		{`curl -u "$API_USER:$API_PASS"`, `curl -u "$API_USER:$API_PASS"`},
		{`curl -u "${API_USER}:${API_PASS}"`, `curl -u "${API_USER}:${API_PASS}"`},
		{`curl -u bob:$API_PASS`, `curl -u bob:$API_PASS`},
		{`curl -u bob:"$API_PASS"`, `curl -u bob:"$API_PASS"`},
		{`curl -u 'bob:$literal'`, `curl -u 'bob:[REDACTED]'`},
		{`curl -u bob:\$literal`, `curl -u bob:[REDACTED]`},
		{`curl -u 'bob:lit$eral'`, `curl -u 'bob:[REDACTED]'`},
		{`curl -u "bob:lit$eral"`, `curl -u "bob:[REDACTED]"`},
		{`curl -u bob https://x.dev`, `curl -u bob https://x.dev`},
		{`docker run --user 1000:1000 …`, `docker run --user 1000:1000 …`},
		{`docker run -u node:node …`, `docker run -u node:node …`},
		{`git push -u origin HEAD:main`, `git push -u origin HEAD:main`},
		{`psql -U postgres -d db`, `psql -U postgres -d db`},
		{`sort -u a:b`, `sort -u a:b`},
		{`curl https://x.dev && docker run -u node:node img`, `curl https://x.dev && docker run -u node:node img`},
		{`curl -pSu bob:pw && sort -u a:b; curl -U bob:pw`, `curl -pSu bob:[REDACTED] && sort -u a:b; curl -U bob:[REDACTED]`},
		{`curl -duser:data -- -u bob:literal`, `curl -duser:data -- -u bob:literal`},
		{`curl -u 'bob:p'" w" -H 'X: a b'`, `curl -u 'bob:[REDACTED]' -H 'X: a b'`},
		{`exit 0 after curl -sSu bob:pw https://x.dev/a`, `exit 0 after curl -sSu bob:[REDACTED] https://x.dev/a`},
		{`Ran the reviewer's smoke check with curl -U 'bob:p w' https://x.dev/a; exit 0.`, `Ran the reviewer's smoke check with curl -U 'bob:[REDACTED]' https://x.dev/a; exit 0.`},
		{`Ran docker run -u node:node curl`, `Ran docker run -u node:node curl`},
		{`curl >response.json -u bob:pw https://x.dev/a`, `curl >response.json -u bob:[REDACTED] https://x.dev/a`},
		{`curl 2>&1 >>"response log" -u bob:pw https://x.dev/a && sort -u a:b`, `curl 2>&1 >>"response log" -u bob:[REDACTED] https://x.dev/a && sort -u a:b`},
		{`curl >-u --user bob:pw https://x.dev/a`, `curl >-u --user bob:[REDACTED] https://x.dev/a`},
		{`curl &>response.log -u bob:pw https://x.dev/a`, `curl &>response.log -u bob:[REDACTED] https://x.dev/a`},
		{`echo result >curl -u node:node`, `echo result >curl -u node:node`},
		{`> curl -u bob:pw https://x.dev/a`, `> curl -u bob:[REDACTED] https://x.dev/a`},
		{`<code>curl -u bob:pw</code>`, `<code>curl -u bob:[REDACTED]</code>`},
		{`curl --data -- --user bob:pw`, `curl --data -- --user bob:[REDACTED]`},
		{`curl --output -- --proxy-user bob:pw`, `curl --output -- --proxy-user bob:[REDACTED]`},
		{`curl --user-agent -u --user bob:pw`, `curl --user-agent -u --user bob:[REDACTED]`},
		{`curl --data-raw -unode:node --user bob:pw`, `curl --data-raw -unode:node --user bob:[REDACTED]`},
		{`curl --data-raw=-unode:node --insecure -u bob:pw`, `curl --data-raw=-unode:node --insecure -u bob:[REDACTED]`},
		{`curl --expand-data -- -u bob:pw`, `curl --expand-data -- -u bob:[REDACTED]`},
		{"curl -u 'bob:\npw' https://x.dev/a", `curl -u 'bob:[REDACTED]' https://x.dev/a`},
		{"curl -U bob:\"p\nw\" https://x.dev/a\nsort -u a:b", "curl -U bob:\"[REDACTED]\" https://x.dev/a\nsort -u a:b"},
	} {
		if got := Credentials(tc.source); got != tc.want {
			t.Errorf("credential masking = %q, want %q", got, tc.want)
		}
		if got := Credentials(tc.want); got != tc.want {
			t.Errorf("credential masking was not idempotent: %q, want %q", got, tc.want)
		}
	}
}

func TestCurlArgv(t *testing.T) {
	for _, tc := range []struct{ source, want []string }{
		{[]string{"curl", "-u", "bob:pw", "https://x.dev/a"}, []string{"curl", "-u", "bob:[REDACTED]", "https://x.dev/a"}},
		{[]string{"curl", "--user=bob:pw"}, []string{"curl", "--user=bob:[REDACTED]"}},
		{[]string{"rtk", "proxy", "curl", "-sSU", "bob:p ' \" $w"}, []string{"rtk", "proxy", "curl", "-sSU", "bob:[REDACTED]"}},
		{[]string{"docker", "run", "-u", "node:node", "curl"}, []string{"docker", "run", "-u", "node:node", "curl"}},
		{[]string{"curl", "--data", "--", "--user", "bob:pw"}, []string{"curl", "--data", "--", "--user", "bob:[REDACTED]"}},
		{[]string{"curl", "--user-agent", "-u", "--user", "bob:pw"}, []string{"curl", "--user-agent", "-u", "--user", "bob:[REDACTED]"}},
		{[]string{"curl", "--data-raw", "-unode:node", "-u", "bob:pw"}, []string{"curl", "--data-raw", "-unode:node", "-u", "bob:[REDACTED]"}},
	} {
		got := CurlArgv(tc.source)
		if !slices.Equal(got, tc.want) || !slices.Equal(CurlArgv(got), tc.want) {
			t.Errorf("curl argv masking = %q, want idempotent %q", got, tc.want)
		}
	}
}
