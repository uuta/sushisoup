// Package redact masks credentials in text sent to external audiences.
package redact

import (
	"path"
	"regexp"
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
		key, _, attached := strings.Cut(arg, "=")
		switch key {
		case "--user", "--proxy-user":
			if attached {
				return len(key) + 1, true
			}
			return len(key), true
		}
		return 0, false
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

// Split evidence into shell words and command boundaries without reformatting
// it. Backticks also delimit inline Markdown commands in reviewer prose.
const curlBoundary = "\r\n&;|()<>`"

var curlShellToken = regexp.MustCompile(`(?:\\(?:\r?\n|[^\r\n])|"(?:[^"\\\r\n]|\\(?:\r?\n|[^\r\n]))*"|'[^'\r\n]*'|[^\s\\"'` + curlBoundary + `])+|[` + curlBoundary + `]`)

type shellByte struct {
	offset int
	quote  byte
}

func maskCurlCommands(s string) string {
	if !strings.Contains(s, "curl") {
		return s
	}
	tokens := curlShellToken.FindAllStringIndex(s, -1)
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
	for _, span := range tokens {
		raw := s[span[0]:span[1]]
		if len(raw) == 1 && strings.Contains(curlBoundary, raw) {
			flush()
			continue
		}
		arg, _ := shellWord(raw)
		if arg == "" && (raw == "\\\n" || raw == "\\\r\n") {
			continue
		}
		if len(args) == 0 {
			switch strings.ToLower(arg) {
			case "-", "*", "i", "we", "reviewer", "ran", "executed", "tested", "checked", "invoked", "verified":
				continue
			}
			if strings.HasSuffix(arg, ":") {
				continue
			}
		}
		args = append(args, arg)
		spans = append(spans, span)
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
