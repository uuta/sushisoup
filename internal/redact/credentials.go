// Package redact masks credentials in text sent to external audiences.
package redact

import (
	"encoding/json"
	"regexp"
	"sort"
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
	shellEscape  = `\\(?:\r\n|(?s:.))`
	doubleQuote  = `"(?:[^"\\]|` + shellEscape + `)*"`
	shellQuote   = `(?:'[^']*'|\$?` + doubleQuote + `)`
	ansiQuote    = `\$'(?:[^'\\]|` + shellEscape + `)*'`
	quotedPart   = `(?:\\"(?:\\{3}"|\\[^"]|[^"\\])*\\"|` + ansiQuote + `|` + shellQuote + `)`
	barePart     = `(?:` + shellEscape + `|[^\s\\$&;'"` + "`" + `<>()|]+|\$)`
	continuation = `\\\r?\n`
	valueGap     = `(?:` + continuation + `[ \t]*)*`
)

var (
	privateKey   = regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z]+ )*PRIVATE KEY-----.*?-----END (?:[A-Z]+ )*PRIVATE KEY-----`)
	userInfo     = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s"'<>@` + "`" + `]+@`)
	authValue    = regexp.MustCompile(`(?i)\b((?:bearer|authorization[ \t]*:[ \t]*(?:basic|token))[ \t]+)[a-z0-9._~+\-/=]+`)
	cookieHeader = regexp.MustCompile(`(?i)(\b(?:set-)?cookie:[ \t]*)(?:[^\s=;"'\x60]+[ \t]*=(?:"[^"\r\n]*"|'[^'\r\n]*'|[^;\r\n"'\x60]*)(?:;[ \t]*)?)+`)
	valuePrefix  = regexp.MustCompile(`(?i)([?&](?:(token|secret|password)|signature|sig|x-amz-credential|x-amz-signature|x-amz-security-token)=)|` +
		`\b(?:[a-z0-9]+[_-])*(?:token|secret|client[_-]?secret|(?:session[_-]?)?cookie|session[_-]?id|password|pgpassword|mysql_pwd|passwd|api[_-]?key|private[_-]?key)(?:[_-][a-z0-9]+)*` +
		`(?:(["'][ \t\r\n]*:[ \t\r\n]*)|["']?(?:\*\*|__)?[ \t]*[:=])(?:\*\*|__)?[ \t]*` + valueGap +
		`|\B--(?:token|secret|password|passwd|api-key|private-key)(?:` + continuation + `)*[ \t]+` + valueGap)
	shellValue  = regexp.MustCompile(`^(?:(` + quotedPart + `)|` + barePart + `)(?:` + quotedPart + `|` + barePart + `)*`)
	queryValue  = regexp.MustCompile(`^(?:"(?:[^"\\\r\n]|\\.)*"|'[^'\r\n]*'|\[REDACTED\]|[^\s&;,'"` + "`" + `<>()|]+)`)
	quoteSpans  = regexp.MustCompile(`(` + ansiQuote + `|` + shellQuote + `)|` + shellEscape)
	contraction = regexp.MustCompile(`(?i)^'(?:s|t|re|ve|d|ll|m)(?:\s|[,!.?:;]\s)`)
	possessive  = regexp.MustCompile(`(?i)^s'(?:\s|[,!.?:;]\s)`)
	variable    = regexp.MustCompile(`^\$(?:[a-zA-Z_][a-zA-Z_0-9]*|\{[a-zA-Z_][a-zA-Z_0-9]*\})$`)
	proseValue  = regexp.MustCompile(`^(\pL+[\p{Pe}\p{Pf}.,!?;:"']*)(?:\s|$)`)
)

// Credentials preserves command syntax and environment-variable references
// while masking literal credentials before evidence is used as PR Markdown.
func Credentials(s string) string {
	return CredentialsWithProse(s, nil)
}

// CredentialsWithProse masks rendered text. proseCodeStarts maps each
// candidate prose value offset to the start of its preceding inline code.
func CredentialsWithProse(s string, proseCodeStarts map[int]int) string {
	maskedText := maskCurl(s)
	maskedText = privateKey.ReplaceAllString(maskedText, masked)
	maskedText = userInfo.ReplaceAllString(maskedText, "${1}"+masked+"@")
	maskedText = authValue.ReplaceAllString(maskedText, "${1}"+masked)
	maskedText = cookieHeader.ReplaceAllString(maskedText, "${1}"+masked)
	if maskedText != s {
		proseCodeStarts = nil // Masking may have shifted the offsets.
	}
	return KnownTokens(maskValues(maskedText, proseCodeStarts))
}

func maskValues(s string, proseCodeStarts map[int]int) string {
	prefixes := valuePrefix.FindAllStringSubmatchIndex(s, -1)
	if len(prefixes) == 0 {
		return s
	}
	spans := quoteSpans.FindAllStringSubmatchIndex(s, -1)
	quotes := spans
	var out strings.Builder
	end := 0
	for _, prefix := range prefixes {
		start := prefix[1]
		if prefix[0] < end {
			continue
		}
		for len(quotes) > 0 && quotes[0][1] <= start {
			quotes = quotes[1:]
		}
		limit := len(s)
		if len(quotes) > 0 {
			limit = enclosingQuoteLimit(s, quotes[0], prefix[0], start)
		}
		length, width := 0, 0
		query := prefix[2] >= 0
		// An ampersand can also be a shell background operator. Look for
		// the query delimiter in the same field before giving it URL boundaries.
		urlQuery := query && inQueryField(s[:prefix[0]+1], spans)
		if !query || prefix[4] >= 0 {
			match := shellValue.FindStringSubmatchIndex(s[start:limit])
			// A quote in prose can appear to enclose the name and end
			// inside its value. Prefer a complete match in that case.
			if limit < len(s) && (match == nil || match[1] < limit-start) {
				match = shellValue.FindStringSubmatchIndex(s[start:])
			}
			if match != nil {
				length = match[1]
				switch {
				case (prefix[6] >= 0 || urlQuery) && match[3] >= 0:
					length = match[3]
				case prefix[6] >= 0:
					length = objectValueEnd(s[start:], length)
				}
				if match[3] == length {
					width = 1
					if s[start] == '$' || s[start] == '\\' {
						width = 2
					}
				}
			}
		}
		if query {
			// Keep the legacy comma boundary for URL parameters. A named
			// assignment can extend a partial match across shell fragments.
			legacy := queryValue.FindString(s[start:])
			if len(legacy) >= length || urlQuery && s[start+len(legacy)] == ',' {
				length, width = len(legacy), 0
				if length > 0 && (legacy[0] == '"' || legacy[0] == '\'') {
					width = 1
				}
			}
		}
		if length == 0 {
			continue
		}
		if codeStart, ok := proseCodeStarts[start]; ok && prefix[0] >= codeStart {
			// The shell scanner can stop inside the word or consume a quoted
			// fragment beyond it. The entire value must fit the prose word.
			if word := proseValue.FindStringSubmatchIndex(s[start:]); word != nil && length <= word[3] {
				continue
			}
		}
		value := s[start : start+length]
		close := 0
		if width > 0 {
			close = 1
			if value[0] == '\\' {
				close = 2
			}
		}
		out.WriteString(s[end:start])
		if !strings.HasPrefix(value, `$'`) && variable.MatchString(value[width:len(value)-close]) {
			out.WriteString(value)
		} else {
			out.WriteString(value[:width])
			out.WriteString(masked)
			out.WriteString(value[len(value)-close:])
		}
		end = start + length
	}
	out.WriteString(s[end:])
	return out.String()
}

func inQueryField(prefix string, spans [][]int) bool {
	start := strings.LastIndexAny(prefix, " \t\r\n`<>") + 1
	for end := len(prefix); end > start; {
		question := strings.LastIndexByte(prefix[start:end], '?') + start
		if question < start {
			break
		}
		span := sort.Search(len(spans), func(i int) bool { return spans[i][1] > question })
		// A quoted URL still has a query if both delimiters are inside
		// the same quote. Skip question marks in earlier quoted arguments.
		if span == len(spans) || spans[span][2] < 0 || spans[span][0] > question || spans[span][1] >= len(prefix) {
			return true
		}
		end = spans[span][0]
	}
	return false
}

// Read a complete unquoted JSON value without treating commas as shell word
// boundaries. Recognize the redaction marker too, so a second pass is stable.
func objectValueEnd(value string, fallback int) int {
	end := len(masked)
	if !strings.HasPrefix(value, masked) {
		decoder := json.NewDecoder(strings.NewReader(value))
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil {
			return fallback
		}
		end = int(decoder.InputOffset())
	}
	after := strings.TrimLeft(value[end:], " \t\r\n")
	if after == "" || (after[0] != ',' && after[0] != '}') {
		return fallback
	}
	return end
}

func enclosingQuoteLimit(s string, span []int, nameStart, valueStart int) int {
	open, close := span[2], span[1]-1
	switch {
	case open < 0 || open >= nameStart || close <= valueStart:
		return len(s)
	case open > 0 && (asciiAlnum(s[open-1]) && contraction.MatchString(s[open:nameStart]) ||
		possessive.MatchString(s[open-1:nameStart]) && startsJoinedQuote(s[close:])):
		// A paired prose apostrophe can end at a quote in the credential.
		return len(s)
	default:
		return close
	}
}

func startsJoinedQuote(s string) bool {
	end := strings.IndexByte(s[1:], '\'')
	if end < 0 {
		return false
	}
	inside := s[1 : 1+end]
	text := strings.TrimSpace(inside)
	// A closing quote followed by a separate same-line argument or a
	// shell operator should still bound the credential.
	return text != "" && !strings.ContainsRune(";&|<>()", rune(text[0])) &&
		(inside[0] == text[0] || strings.ContainsRune(inside, '\n'))
}
