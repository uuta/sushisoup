// Package redact masks credentials in text sent to external audiences.
package redact

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

const masked = "[REDACTED]"

var knownSecretRE = regexp.MustCompile(`(?:^|[^a-zA-Z0-9])((?:github_pat_[A-Za-z0-9_]{20,}|gh[pousr]_[A-Za-z0-9_]{20,}|sk-[A-Za-z0-9_-]{20,}|AKIA[0-9A-Z]{16}))`)

// KnownTokens preserves adjacent characters, including Markdown delimiters.
func KnownTokens(s string) string {
	var out strings.Builder
	end := 0
	for search := 0; search < len(s); {
		match := knownSecretRE.FindStringSubmatchIndex(s[search:])
		if match == nil {
			break
		}
		start, stop := search+match[2], search+match[3]
		if start > 0 && asciiAlnum(s[start-1]) || stop < len(s) && asciiAlnum(s[stop]) {
			// A rejected match can contain a second token with valid boundaries.
			search = start + 1
			continue
		}
		out.WriteString(s[end:start])
		out.WriteString(masked)
		end, search = stop, stop
	}
	out.WriteString(s[end:])
	return out.String()
}

func asciiAlnum(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}

const shellValue = `("(?:[^"\\\r\n]|\\.)*"|'[^'\r\n]*'|\[REDACTED\]|[^\s&;,'"` + "`" + `<>()|]+)`

var (
	privateKey = regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z]+ )*PRIVATE KEY-----.*?-----END (?:[A-Z]+ )*PRIVATE KEY-----`)
	userInfo   = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s"'<>@` + "`" + `]+@`)
	authValue  = regexp.MustCompile(`(?i)\b((?:bearer|authorization[ \t]*:[ \t]*(?:basic|token))[ \t]+)[a-z0-9._~+\-/=]+`)
	assignment = regexp.MustCompile(`(?i)(\b(?:[a-z0-9]+[_-])*(?:token|secret|password|pgpassword|mysql_pwd|passwd|api[_-]?key|private[_-]?key)(?:[_-][a-z0-9]+)*["']?(?:\*\*|__)?[ \t]*[:=](?:\*\*|__)?[ \t]*|\B--(?:token|secret|password|passwd|api-key|private-key)[ \t]+)` + shellValue)
	queryValue = regexp.MustCompile(`(?i)([?&](?:token|secret|password|signature|sig|x-amz-credential|x-amz-signature|x-amz-security-token)=)` + shellValue)
	variable   = regexp.MustCompile(`^\$(?:[a-zA-Z_][a-zA-Z_0-9]*|\{[a-zA-Z_][a-zA-Z_0-9]*\})$`)
)

// Credentials preserves command syntax and environment-variable references
// while masking literal credentials before evidence is used as PR Markdown.
func Credentials(s string) string {
	s = maskCurlCommands(s)
	s = privateKey.ReplaceAllString(s, masked)
	s = userInfo.ReplaceAllString(s, "${1}"+masked+"@")
	s = authValue.ReplaceAllString(s, "${1}"+masked)
	s = maskValues(s, queryValue)
	s = maskValues(s, assignment)
	return KnownTokens(s)
}

// CurlArgv masks curl's authentication arguments before shell quoting. Argv
// values are literal, so dollar signs in them do not denote shell expansions.
func CurlArgv(args []string) []string {
	args = append([]string(nil), args...)
	maskCurlArgs(args, func(i, colon int) {
		args[i] = args[i][:colon+1] + masked
	})
	return args
}

func maskCurlArgs(args []string, replace func(arg, colon int)) {
	if len(args) >= 2 && args[0] == "rtk" && args[1] == "proxy" {
		maskCurlArgs(args[2:], func(i, colon int) { replace(i+2, colon) })
		return
	}
	if len(args) == 0 || path.Base(args[0]) != "curl" {
		return
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return
		}
		start, auth := curlOptionValue(arg)
		if start == 0 {
			continue
		}
		if start == len(arg) && !strings.HasSuffix(arg, "=") {
			i++
			if i == len(args) {
				return
			}
			arg, start = args[i], 0
		}
		if colon := strings.IndexByte(arg[start:], ':'); auth && colon >= 0 && start+colon+1 < len(arg) {
			replace(i, start+colon)
		}
	}
}

// A value-taking option ends a short-option bundle. Its remaining bytes are
// an attached value, even when they contain u or U.
func curlOptionValue(arg string) (start int, auth bool) {
	if strings.HasPrefix(arg, "--") {
		key, value, _ := strings.Cut(arg[2:], "=")
		key = strings.TrimPrefix(key, "expand-")
		if !slices.Contains(curlLongOptionsWithValue, key) {
			return 0, false
		}
		return len(arg) - len(value), key == "user" || key == "proxy-user"
	}
	if strings.HasPrefix(arg, "-") {
		const takesValue = "AbcCdDEeFhHKmoPQrtTuUXxyYzw"
		for i := 1; i < len(arg); i++ {
			if strings.IndexByte(takesValue, arg[i]) >= 0 {
				return i + 1, arg[i] == 'u' || arg[i] == 'U'
			}
		}
	}
	return 0, false
}

// The string, file, number and duration operands in curl's tool_getparam.c
// option table, including older names. Evidence may come from another host,
// so this must not consult the locally installed curl at runtime.
var curlLongOptionsWithValue = strings.Fields(`
abstract-unix-socket alt-svc aws-sigv4 cacert capath cert cert-type ciphers config
connect-timeout connect-to continue-at cookie cookie-jar create-file-mode crlfile curves data
data-ascii data-binary data-raw data-urlencode delegation dns-interface dns-ipv4-addr
dns-ipv6-addr dns-servers doh-url dump-header ech egd-file engine etag-compare etag-save
expect100-timeout form form-string ftp-account ftp-alternative-to-user ftp-method ftp-port
ftp-ssl-ccc-mode happy-eyeballs-timeout-ms haproxy-clientip header help hostpubmd5
hostpubsha256 hsts httpsig-algo httpsig-headers httpsig-key httpsig-keyid interface ip-tos
ipfs-gateway json keepalive-cnt keepalive-time key key-type knownhosts krb krb4 libcurl
limit-rate local-port login-options mail-auth mail-from mail-rcpt max-filesize max-redirs
max-time netrc-file noproxy oauth2-bearer output output-dir parallel-max parallel-max-host
pass pinnedpubkey preproxy proto proto-default proto-redir proxy proxy-cacert proxy-capath
proxy-cert proxy-cert-type proxy-ciphers proxy-crlfile proxy-header proxy-key proxy-key-type
proxy-pass proxy-pinnedpubkey proxy-service-name proxy-tls13-ciphers proxy-tlsauthtype
proxy-tlspassword proxy-tlsuser proxy-user proxy1.0 pubkey quote random-file range rate
referer request request-target resolve retry retry-delay retry-max-time sasl-authzid
service-name sigalgs socks4 socks4a socks5 socks5-gssapi-service socks5-hostname speed-limit
speed-time ssl-sessions stderr telnet-option tftp-blksize time-cond tls-max tls13-ciphers
tlsauthtype tlspassword tlsuser trace trace-ascii trace-config unix-socket upload-file
upload-flags url url-query user user-agent variable vlan-priority write-out
`)

// Backticks delimit Markdown commands. Within a curl invocation, quoted
// arguments can span lines and shell redirections consume a separate word.
const (
	curlBoundary       = "\r\n&;|()`"
	curlRedirect       = `&>>?|[0-9]*(?:<<<|<<-?|<>|>>|>\||>&|<&|[<>])`
	curlWord           = `\\(?:\r?\n|[^\r\n])|[^\s\\"'<>` + curlBoundary + `]`
	curlEvidencePrefix = `^[ \t]*(?:[-*>][ \t]+)?(?:[\w-]+:[ \t]+)*`
	curlWrapper        = `(?:rtk[ \t]+proxy[ \t]+)?`
)

var (
	curlShellToken = regexp.MustCompile(`(</?[a-zA-Z][a-zA-Z0-9-]*>|` + curlRedirect + `|[` + curlBoundary + `])|(?:` + curlWord + `|"(?:[^"\\\r\n]|\\(?:\r?\n|[^\r\n]))*"|'[^'\r\n]*')+`)
	curlArgToken   = regexp.MustCompile(`(` + curlRedirect + `|[` + curlBoundary + `])|(?:` + curlWord + `|"(?:[^"\\]|\\[\s\S])*"|'[^']*')+`)
	curlLead       = regexp.MustCompile(curlEvidencePrefix + curlWrapper + `$`)
	// Skip reporting prose before lexing the command: a prose apostrophe
	// must not consume the opening quote of a password later on the line.
	curlProseCommand = regexp.MustCompile(`(?i)` + curlEvidencePrefix + `(?:(?:i|we|reviewer)[ \t]+)?` +
		`(?:(?:ran|executed|tested|checked|invoked|verified)(?:[ \t]+(?:[^` + curlBoundary + `]*?[ \t]+)?(?:after|with|using|via))?[ \t]+|` +
		`(?:exit|exited|passed|failed|succeeded|completed)\b[^` + curlBoundary + `]*?[ \t]+(?:after|with|using|via)[ \t]+)` +
		curlWrapper + `((?:[^\s"'<>` + curlBoundary + `]+/)?curl|'curl'|"curl")(?:[ \t<>]|\\\r?\n|$)`)
)

type shellByte struct {
	offset int
	quote  byte
}

func maskCurlCommands(s string) string {
	if !strings.Contains(s, "curl") {
		return s
	}
	var out strings.Builder
	var args []string
	var spans [][]int
	end := 0
	flush := func() {
		maskCurlArgs(args, func(i, colon int) {
			start, stop := spans[i][0], spans[i][1]
			word := s[start:stop]
			_, positions := shellWord(word)
			separator := positions[colon]
			prefix := separator.offset + 1
			quote := separator.quote
			if quote == 0 && (word[prefix] == '\'' || word[prefix] == '"') {
				quote = word[prefix]
				prefix++
			}
			password := word[prefix:]
			if quote == '"' {
				password = strings.TrimSuffix(password, `"`)
			}
			if quote != '\'' && variable.MatchString(password) {
				return
			}
			out.WriteString(s[end : start+prefix])
			out.WriteString(masked)
			if quote != 0 {
				out.WriteByte(quote)
			}
			end = stop
		})
		args, spans = args[:0], spans[:0]
	}
	segment, skipTarget := 0, false
	for offset := 0; offset < len(s); {
		if offset == segment {
			if prose := curlProseCommand.FindStringSubmatchIndex(s[offset:]); prose != nil {
				offset += prose[2]
				segment = offset
			}
		}
		lexer := curlShellToken
		if len(args) > 0 {
			lexer = curlArgToken
		}
		match := lexer.FindStringSubmatchIndex(s[offset:])
		if match == nil {
			break
		}
		start, stop := offset+match[0], offset+match[1]
		offset = stop
		raw := s[start:stop]
		if match[2] >= 0 {
			tag := raw[0] == '<' && len(raw) > 2 && strings.HasSuffix(raw, ">")
			blockquote := raw == ">" && strings.TrimSpace(s[segment:start]) == "" && stop < len(s) && s[stop] == ' '
			if tag || blockquote || !strings.ContainsAny(raw, "<>") {
				flush()
				segment, skipTarget = stop, false
				continue
			}
			skipTarget = true
			continue
		}
		if raw == "\\\n" || raw == "\\\r\n" {
			continue
		}
		if skipTarget {
			skipTarget = false
			continue
		}
		arg, _ := shellWord(raw)
		if len(args) == 0 && (path.Base(arg) != "curl" || !curlLead.MatchString(s[segment:start])) {
			continue
		}
		args = append(args, arg)
		spans = append(spans, []int{start, stop})
	}
	flush()
	out.WriteString(s[end:])
	return out.String()
}

// Keep a source position per decoded byte so replacing a password can preserve
// the username and close any quote which was open at the separator.
func shellWord(raw string) (string, []shellByte) {
	var word strings.Builder
	var positions []shellByte
	var quote byte
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		switch {
		case b == quote:
			quote = 0
			continue
		case quote == 0 && (b == '\'' || b == '"'):
			quote = b
			continue
		case b == '\\' && quote != '\'' && i+1 < len(raw):
			next := raw[i+1]
			if next == '\r' && i+2 < len(raw) && raw[i+2] == '\n' {
				i++
				next = '\n'
			}
			if next == '\n' {
				i++
				continue
			}
			if quote == 0 || strings.IndexByte("$`\"\\", next) >= 0 {
				i++
				b = next
			}
		}
		word.WriteByte(b)
		positions = append(positions, shellByte{i, quote})
	}
	return word.String(), positions
}

func maskValues(s string, pattern *regexp.Regexp) string {
	return pattern.ReplaceAllStringFunc(s, func(match string) string {
		parts := pattern.FindStringSubmatch(match)
		value := parts[2]
		if variable.MatchString(strings.Trim(value, "\"'")) {
			return match
		}
		if value[0] == '"' || value[0] == '\'' {
			return parts[1] + value[:1] + masked + value[:1]
		}
		return parts[1] + masked
	})
}
