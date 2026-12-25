package redact

import (
	"slices"
	"testing"
)

func TestCurlCredentials(t *testing.T) {
	const maskedUser = "bob:[REDACTED]"
	for _, tc := range []struct{ name, source, want string }{
		{"long", "curl --user bob:pw https://x.dev/a", "curl --user " + maskedUser + " https://x.dev/a"},
		{"long attached", "curl --user=bob:pw", "curl --user=" + maskedUser},
		{"short", "curl -u bob:pw", "curl -u " + maskedUser},
		{"short attached", "curl -ubob:pw", "curl -u" + maskedUser},
		{"short group", "curl -sSu bob:pw", "curl -sSu " + maskedUser},
		{"single quotes", "curl -u 'bob:p w' https://x.dev/a", "curl -u '" + maskedUser + "' https://x.dev/a"},
		{"double quotes", "curl -u \"bob:p w\" https://x.dev/a", "curl -u \"" + maskedUser + "\" https://x.dev/a"},
		{"password quotes", "curl -u bob:'p w' https://x.dev/a", "curl -u bob:'[REDACTED]' https://x.dev/a"},
		{"multiline quotes", "curl -u 'bob:\nfixture-pw' https://x.dev/a", "curl -u '" + maskedUser + "' https://x.dev/a"},
		{"escaped separator and password", "curl -u bob\\:p\\ w", "curl -u bob\\:[REDACTED]"},
		{"long proxy", "curl --proxy-user bob:pw", "curl --proxy-user " + maskedUser},
		{"short proxy", "curl -U bob:pw", "curl -U " + maskedUser},
		{"continuation", "curl -s https://x.dev \\\n  -u bob:pw", "curl -s https://x.dev \\\n  -u " + maskedUser},
		{"shell list", "cd a && curl -u bob:pw", "cd a && curl -u " + maskedUser},
		{"wrapper", "rtk proxy curl -u bob:pw", "rtk proxy curl -u " + maskedUser},
		{"condition", "if curl -u bob:pw https://x.dev; then echo ok; fi", "if curl -u " + maskedUser + " https://x.dev; then echo ok; fi"},
		{"negated loop", "while ! curl -u bob:pw https://x.dev; do echo retry; done", "while ! curl -u " + maskedUser + " https://x.dev; do echo retry; done"},
		{"timed invocation", "time curl -u bob:pw https://x.dev", "time curl -u " + maskedUser + " https://x.dev"},
		{"xargs invocation", "xargs -n1 curl -u bob:pw https://x.dev", "xargs -n1 curl -u " + maskedUser + " https://x.dev"},
		{"container invocation", "docker exec app curl -u bob:pw http://localhost", "docker exec app curl -u " + maskedUser + " http://localhost"},
		{"ssh invocation", "ssh host 'curl -u bob:pw https://x.dev'", "ssh host 'curl -u " + maskedUser + " https://x.dev'"},
		{"single-quoted bash invocation", "bash -c 'curl -u bob:pw https://x.dev'", "bash -c 'curl -u " + maskedUser + " https://x.dev'"},
		{"escaped bash argument quotes", "bash -c \"curl -u \\\"bob:part1 part2\\\" https://x.dev\"", "bash -c \"curl -u \\\"" + maskedUser + "\\\" https://x.dev\""},
		{"quoted name and password", "curl -u 'bob':\"p w\"", "curl -u 'bob':\"[REDACTED]\""},
		{"shell list continuation", "cd a && \\\n  curl -u bob:pw", "cd a && \\\n  curl -u " + maskedUser},
		{"wrapper continuation", "rtk proxy \\\n  curl -u bob:pw", "rtk proxy \\\n  curl -u " + maskedUser},
		{"redirection", "curl 2>&1 >/dev/null -u bob:pw", "curl 2>&1 >/dev/null -u " + maskedUser},
		{"comparison operator", "curl >|output --proxy-user bob:pw", "curl >|output --proxy-user " + maskedUser},
		{"comment", "curl https://x.dev # wasn't checked\ncurl -u 'bob:p w'", "curl https://x.dev # wasn't checked\ncurl -u '" + maskedUser + "'"},
		{"prose", "Smoke check passed after curl -u bob:pw https://x.dev/a", "Smoke check passed after curl -u " + maskedUser + " https://x.dev/a"},
		{"outcome from curl", "Smoke check succeeded with status 0 from curl -u bob:pw https://x.dev/a", "Smoke check succeeded with status 0 from curl -u " + maskedUser + " https://x.dev/a"},
		{"quoted outcome", "The command was \"curl -u bob:pw https://x.dev/a\". Exit 0.", "The command was \"curl -u " + maskedUser + " https://x.dev/a\". Exit 0."},
		{"outcome with curl", "Smoke check passed with curl -u bob:pw", "Smoke check passed with curl -u " + maskedUser},
		{"colon prose", "I ran: curl -u bob:pw https://x.dev/a", "I ran: curl -u " + maskedUser + " https://x.dev/a"},
		{"double-quoted invocation", "Passed after \"curl -u bob:pw https://x.dev/a\"", "Passed after \"curl -u " + maskedUser + " https://x.dev/a\""},
		{"escaped inner quotes", "Passed after \"curl -u \\\"bob:part1 part2\\\" https://x.dev/a\"", "Passed after \"curl -u \\\"" + maskedUser + "\\\" https://x.dev/a\""},
		{"single-quoted invocation with argument quotes", "Passed after 'curl -u \"bob:p w\"'", "Passed after 'curl -u \"" + maskedUser + "\"'"},
		{"invocation quote adjacent to password", "Passed after \"curl -u bob:pw\" and reported success", "Passed after \"curl -u " + maskedUser + "\" and reported success"},
		{"quoted executable", "'curl' -u bob:pw", "'curl' -u " + maskedUser},
		{"long option operands", "curl --header --user --data '--proxy-user=bob:payload' --resolve=x:80:127.0.0.1 -u bob:pw", "curl --header --user --data '--proxy-user=" + maskedUser + "' --resolve=x:80:127.0.0.1 -u " + maskedUser},
		{"short option operands", "curl -sH-u -o -U --user bob:pw", "curl -sH-u -o -U --user " + maskedUser},
		{"literal dollar", "curl -u bob:pw$API_PASS", "curl -u " + maskedUser},
		{"escaped dollar", "curl -u bob:\\$API_PASS", "curl -u " + maskedUser},
		{"single-quoted dollar", "curl -u 'bob:$API_PASS'", "curl -u '" + maskedUser + "'"},
		{"single-quoted password", "curl -u bob:'${API_PASS}'", "curl -u bob:'[REDACTED]'"},
		{"partially literal dollar", "curl -u bob:$API'_PASS'", "curl -u " + maskedUser + "''"},
		{"after option terminator", "curl -- -u node:node", "curl -- -u node:[REDACTED]"},
		{"option-looking data", "curl --data --user bob:payload", "curl --data --user " + maskedUser},
		{"container named curl", "docker run --name curl -u 1000:1000 img", "docker run --name curl -u 1000:[REDACTED] img"},
		{"filename named curl", "sort curl -u a:b", "sort curl -u a:[REDACTED]"},
		{"non-curl flags after mention", "sort with curl -u a:b", "sort with curl -u a:[REDACTED]"},
		{"non-curl flags after invocation", "curl https://x.dev && docker run -u node:node img", "curl https://x.dev && docker run -u node:[REDACTED] img"},
		{"only after first mention", "docker run -u node:node img && curl -u bob:pw", "docker run -u node:node img && curl -u " + maskedUser},
		{"multiple credentials", "curl -u bob:pw --proxy-user proxy:pw", "curl -u " + maskedUser + " --proxy-user proxy:[REDACTED]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Credentials(tc.source)
			if got != tc.want {
				t.Fatalf("Credentials(%q) = %q, want %q", tc.source, got, tc.want)
			}
			if repeated := Credentials(got); repeated != got {
				t.Fatalf("second Credentials call = %q, want %q", repeated, got)
			}
		})
	}

	for _, source := range []string{
		"curl -u \"$API_USER:$API_PASS\"",
		"curl -u \"\u0024{API_USER}:\u0024{API_PASS}\"",
		"curl -u bob:$API_PASS",
		"curl -u bob https://x.dev:8443/a",
		"curl --user-agent bob:payload",
		"curl --proxy-user-agent bob:payload",
		"docker run --user 1000:1000 img",
		"docker run -u node:node img",
		"git push -u origin HEAD:main",
		"psql -U postgres -d db",
		"sort -u a:b",
		"curling -u bob:pw",
	} {
		t.Run(source, func(t *testing.T) {
			if got := Credentials(source); got != source {
				t.Fatalf("Credentials(%q) = %q, want unchanged", source, got)
			}
		})
	}
}

func TestCurlArgv(t *testing.T) {
	for _, tc := range []struct{ source, want []string }{
		{[]string{"curl", "-u", "bob:pw", "https://x.dev/a"}, []string{"curl", "-u", "bob:[REDACTED]", "https://x.dev/a"}},
		{[]string{"curl", "--user=bob:pw"}, []string{"curl", "--user=bob:[REDACTED]"}},
		{[]string{"rtk", "proxy", "curl", "-u", "bob:pw"}, []string{"rtk", "proxy", "curl", "-u", "bob:[REDACTED]"}},
		{[]string{"curl", "--data", "--user=bob:payload", "--header", "--user", "-u", "bob:p w\n'pw"}, []string{"curl", "--data", "--user=bob:[REDACTED]", "--header", "--user", "-u", "bob:[REDACTED]"}},
		{[]string{"docker", "exec", "app", "curl", "-u", "bob:p w"}, []string{"docker", "exec", "app", "curl", "-u", "bob:[REDACTED]"}},
		{[]string{"curl", "--user-agent", "bob:payload"}, []string{"curl", "--user-agent", "bob:payload"}},
		{[]string{"curl", "-U", "$API_USER:$API_PASS"}, []string{"curl", "-U", "$API_USER:[REDACTED]"}},
		{[]string{"curl", "--user=bob:${API_PASS}"}, []string{"curl", "--user=bob:[REDACTED]"}},
		{[]string{"docker", "run", "-u", "node:node"}, []string{"docker", "run", "-u", "node:node"}},
	} {
		args := slices.Clone(tc.source)
		CurlArgv(args)
		if !slices.Equal(args, tc.want) {
			t.Fatalf("CurlArgv(%q) produced %q, want %q", tc.source, args, tc.want)
		}
		CurlArgv(args)
		if !slices.Equal(args, tc.want) {
			t.Fatalf("second CurlArgv call produced %q, want %q", args, tc.want)
		}
	}
}
