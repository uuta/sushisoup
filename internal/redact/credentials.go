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
	s = maskCurl(s)
	s = privateKey.ReplaceAllString(s, masked)
	s = userInfo.ReplaceAllString(s, "${1}"+masked+"@")
	s = authValue.ReplaceAllString(s, "${1}"+masked)
	s = maskValues(s, queryValue)
	s = maskValues(s, assignment)
	return KnownTokens(s)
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
