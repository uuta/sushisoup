// Package redact masks credentials in text sent to external audiences.
package redact

import (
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

const (
	curlFlag = `(?:--(?:proxy-)?user=?|-[[:alnum:]#:]*?[uU])`
)

var (
	curlMention     = regexp.MustCompile(`\bcurl\b`)
	curlTextFlag    = regexp.MustCompile(`(?:^|[\s"'` + "`" + `=(<>;|&])(` + curlFlag + `)`)
	curlArgFlag     = regexp.MustCompile("^" + curlFlag)
	curlSpace       = regexp.MustCompile(`^(?:\s|\\\r?\n)*`)
	curlQuotedValue = regexp.MustCompile(`^(?:\\"(?:\\\\\\"|\\[^"]|[^\\])*\\"|"(?:\\(?s:.)|[^"\\])*"|'[^']*')`)
	curlBareValue   = regexp.MustCompile(`^(?:\\[^"\r\n]|[^\s\\'"` + "`" + `;&|<>()])+`)
)

// Apply the conservative evidence rule to text after the first whole-word
// curl. The surrounding words and shell syntax do not affect flag matching.
func maskCurl(s string) string {
	mention := curlMention.FindStringIndex(s)
	if mention == nil {
		return s
	}
	var out strings.Builder
	end := 0
	tail := s[mention[1]:]
	for _, flag := range curlTextFlag.FindAllStringSubmatchIndex(tail, -1) {
		option, after := tail[flag[2]:flag[3]], tail[flag[3]:]
		space := len(curlSpace.FindString(after))
		valueStart := mention[1] + flag[3] + space
		if valueStart < end || space == 0 && curlLongNeedsSpace(option) {
			continue
		}
		passwordStart, passwordEnd, replacement := curlTextPassword(s[valueStart:])
		if replacement == "" {
			continue
		}
		out.WriteString(s[end : valueStart+passwordStart])
		out.WriteString(replacement)
		end = valueStart + passwordEnd
	}
	if end == 0 {
		return s
	}
	out.WriteString(s[end:])
	return out.String()
}

func curlLongNeedsSpace(option string) bool {
	return strings.HasPrefix(option, "--") && !strings.HasSuffix(option, "=")
}

// Locate the password within a whole quoted value or a name:value pair with
// individually quoted parts. Quotation delimiters remain in the evidence.
func curlTextPassword(value string) (start, end int, replacement string) {
	if name := curlQuotedValue.FindString(value); name != "" {
		width := curlQuoteWidth(name)
		if colon := strings.IndexByte(name[width:len(name)-width], ':'); colon >= 0 {
			start, end = width+colon+1, len(name)-width
			return start, end, curlPasswordMask(name[start:end], name[0] != '\'')
		}
		if len(name) < len(value) && value[len(name)] == ':' {
			return curlPasswordPart(value, len(name)+1)
		}
		return 0, 0, ""
	}
	bare := curlBareValue.FindString(value)
	if colon := strings.IndexByte(bare, ':'); colon >= 0 {
		return curlPasswordPart(value, colon+1)
	}
	return 0, 0, ""
}

func curlPasswordPart(value string, start int) (int, int, string) {
	if quoted := curlQuotedValue.FindString(value[start:]); quoted != "" {
		width := curlQuoteWidth(quoted)
		end := start + len(quoted) - width
		return start + width, end, curlPasswordMask(value[start+width:end], quoted[0] != '\'')
	}
	password := curlBareValue.FindString(value[start:])
	end := start + len(password)
	if password != "" {
		// Adjacent quote fragments without whitespace are part of the
		// credential, including a variable followed by a literal suffix.
		suffix := curlQuotedValue.FindString(value[end:])
		if suffix != "" && !strings.ContainsAny(suffix, " \t\r\n") {
			width := curlQuoteWidth(suffix)
			return start, end + len(suffix), masked + suffix[:width] + suffix[len(suffix)-width:]
		}
	}
	return start, end, curlPasswordMask(password, true)
}

func curlQuoteWidth(s string) int {
	if s[0] == '\\' {
		return 2
	}
	return 1
}

func curlPasswordMask(password string, expands bool) string {
	if password == "" || password == masked || expands && variable.MatchString(password) {
		return ""
	}
	return masked
}

// CurlArgv applies the same flag rule to decoded arguments after curl. Whole
// values can contain whitespace, and decoded arguments cannot expand variables.
func CurlArgv(args []string) {
	for i, arg := range args {
		if curlMention.MatchString(arg) {
			maskCurlArgs(args[i+1:])
			return
		}
	}
}

func maskCurlArgs(args []string) {
	for i := 0; i < len(args); i++ {
		flag := curlArgFlag.FindStringIndex(args[i])
		if flag == nil {
			continue
		}
		start := flag[1]
		value := i
		if start == len(args[i]) {
			value++
			start = 0
			if value == len(args) {
				break
			}
		} else if curlLongNeedsSpace(args[i][:start]) {
			continue
		}
		name, password, ok := strings.Cut(args[value][start:], ":")
		if replacement := curlPasswordMask(password, false); ok && replacement != "" {
			args[value] = args[value][:start] + name + ":" + replacement
			i = value
		}
	}
}

func asciiAlnum(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}

const (
	queryShellValue = `("(?:[^"\\\r\n]|\\.)*"|'[^'\r\n]*'|\[REDACTED\]|[^\s&;,'"` + "`" + `<>()|]+)`
	queryName       = `[?&](?:token|secret|password|signature|sig|x-amz-credential|x-amz-signature|x-amz-security-token)=`
	doubleQuoted    = `"(?:\\(?s:.)|[^"\\])*"`
	singleQuoted    = `'[^']*'`
	shellQuoted     = `(?:\\"(?:\\\\\\"|\\[^"]|[^"\\])*\\"|\$?` + doubleQuoted + `|\$'(?:\\(?s:.)|[^'\\])*'|` + singleQuoted + `)`
	shellBare       = `(?:\\\r?\n|\\[^\r\n]|[^\s\\&;,'"` + "`" + `<>()|]+)`
	optionSpace     = `(?:[ \t]*(?:\\\r?\n[ \t]*)+|[ \t]+)`
)

var (
	privateKey = regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z]+ )*PRIVATE KEY-----.*?-----END (?:[A-Z]+ )*PRIVATE KEY-----`)
	userInfo   = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s"'<>@` + "`" + `]+@`)
	authValue  = regexp.MustCompile(`(?i)\b((?:bearer|authorization[ \t]*:[ \t]*(?:basic|token))[ \t]+)[a-z0-9._~+\-/=]+`)
	assignment = regexp.MustCompile(`(?i)\b(?:[a-z0-9]+[_-])*(?:token|secret|password|pgpassword|mysql_pwd|passwd|api[_-]?key|private[_-]?key)(?:[_-][a-z0-9]+)*["']?(?:\*\*|__)?[ \t]*[:=](?:\*\*|__)?[ \t]*|\B--(?:token|secret|password|passwd|api-key|private-key)` + optionSpace)
	queryValue = regexp.MustCompile(`(?i)(` + queryName + `)` + queryShellValue)
	queryField = regexp.MustCompile(`(?i)^` + queryName + `$`)
	jsonKeyEnd = regexp.MustCompile(`"[ \t]*:[ \t]*$`)
	quoteSpans = regexp.MustCompile(`\\(?s:.)|[\pL\pN_]'|` + doubleQuoted + `|` + singleQuoted)
	shellValue = regexp.MustCompile(`^(?:` + shellQuoted + `|` + shellBare + `)+`)
	wholeQuote = regexp.MustCompile(`^` + shellQuoted + `$`)
	variable   = regexp.MustCompile(`^\$(?:[a-zA-Z_][a-zA-Z_0-9]*|\{[a-zA-Z_][a-zA-Z_0-9]*\})$`)
)

// Credentials preserves command syntax and environment-variable references
// while masking literal credentials before evidence is used as PR Markdown.
func Credentials(s string) string {
	s = maskCurl(s)
	s = privateKey.ReplaceAllString(s, masked)
	s = userInfo.ReplaceAllString(s, "${1}"+masked+"@")
	s = authValue.ReplaceAllString(s, "${1}"+masked)
	s = maskValues(s)
	s = maskQueryValues(s)
	return KnownTokens(s)
}

func maskValues(s string) string {
	fields := assignment.FindAllStringIndex(s, -1)
	if len(fields) == 0 {
		return s
	}
	quotes := quoteSpans.FindAllStringIndex(s, -1)
	var out strings.Builder
	end := 0
	for _, field := range fields {
		start, valueStart := field[0], field[1]
		if start < end || start > 0 && queryField.MatchString(s[start-1:valueStart]) {
			continue
		}
		for len(quotes) > 0 && quotes[0][1] <= valueStart {
			quotes = quotes[1:]
		}
		limit := len(s)
		if len(quotes) > 0 {
			open, close := quotes[0][0], quotes[0][1]
			switch {
			case open < start && (s[open] == '"' || s[open] == '\''):
				// The named option is inside a quoted command or JSON string.
				limit = close - 1
			case open == valueStart && s[open] == '"' && jsonKeyEnd.MatchString(s[start:valueStart]):
				limit = close
			}
		}
		value := shellValue.FindString(s[valueStart:limit])
		if value == "" {
			continue
		}
		out.WriteString(s[end:valueStart])
		out.WriteString(maskShellValue(value))
		end = valueStart + len(value)
	}
	out.WriteString(s[end:])
	return out.String()
}

func maskShellValue(value string) string {
	open, close := 0, 0
	if wholeQuote.MatchString(value) {
		open, close = 1, 1
		switch value[0] {
		case '$':
			open = 2
		case '\\':
			open, close = 2, 2
		}
	}
	if value[:open] != "$'" && variable.MatchString(value[open:len(value)-close]) {
		return value
	}
	return value[:open] + masked + value[len(value)-close:]
}

func maskQueryValues(s string) string {
	return queryValue.ReplaceAllStringFunc(s, func(match string) string {
		parts := queryValue.FindStringSubmatch(match)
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
