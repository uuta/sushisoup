package redact

import (
	"regexp"
	"slices"
	"strings"
)

// Only options that consume an operand matter here. The names and short
// forms follow curl's src/tool_getparam.c option table.
var curlLongOperands = strings.Fields(`
	abstract-unix-socket alt-svc aws-sigv4 cacert capath cert cert-type ciphers
	config connect-timeout connect-to continue-at cookie cookie-jar create-file-mode
	crlfile curves data data-ascii data-binary data-raw data-urlencode delegation
	dns-interface dns-ipv4-addr dns-ipv6-addr dns-servers doh-url dump-header ech
	egd-file engine etag-compare etag-save expect100-timeout form form-string
	ftp-account ftp-alternative-to-user ftp-method ftp-port ftp-ssl-ccc-mode
	happy-eyeballs-timeout-ms haproxy-clientip header help hostpubmd5 hostpubsha256
	hsts httpsig-algo httpsig-headers httpsig-key httpsig-keyid interface ip-tos
	ipfs-gateway json keepalive-cnt keepalive-time key key-type knownhosts krb krb4
	libcurl limit-rate local-port login-options mail-auth mail-from mail-rcpt
	max-filesize max-redirs max-time netrc-file noproxy oauth2-bearer output output-dir
	parallel-max parallel-max-host pass pinnedpubkey preproxy proto proto-default
	proto-redir proxy proxy-cacert proxy-capath proxy-cert proxy-cert-type proxy-ciphers
	proxy-crlfile proxy-header proxy-key proxy-key-type proxy-pass proxy-pinnedpubkey
	proxy-service-name proxy-tls13-ciphers proxy-tlsauthtype proxy-tlspassword
	proxy-tlsuser proxy1.0 pubkey quote random-file range rate referer request
	request-target resolve retry retry-delay retry-max-time sasl-authzid service-name
	sigalgs socks4 socks4a socks5 socks5-gssapi-service socks5-hostname speed-limit
	speed-time ssl-sessions stderr telnet-option tftp-blksize time-cond tls-max
	tls13-ciphers tlsauthtype tlspassword tlsuser trace trace-ascii trace-config
	unix-socket upload-file upload-flags url url-query user-agent variable
	vlan-priority write-out`)

const curlShortOperands = "EKCbcdDFPHhmoxQreXYytzTAw"

type curlOperand uint8

const (
	curlOption curlOperand = iota
	curlOtherValue
	curlAuthValue
	curlPositional
)

// password returns the byte offset of a password in this argument, or -1.
func (next *curlOperand) password(arg string, source []curlSourceByte) int {
	operand, start := *next, 0
	if operand == curlPositional {
		return -1
	}
	*next = curlOption
	if operand == curlOption {
		operand, start = curlValue(arg)
		if start < 0 {
			*next = operand
			return -1
		}
	}
	if operand != curlAuthValue {
		return -1
	}
	colon := strings.IndexByte(arg[start:], ':')
	if colon < 0 {
		return -1
	}
	start += colon + 1
	password := arg[start:]
	if password == "" || password == masked {
		return -1
	}
	if source != nil && variable.MatchString(password) && shellExpansion(source[start:]) {
		return -1
	}
	return start
}

func shellExpansion(source []curlSourceByte) bool {
	return !slices.ContainsFunc(source, func(b curlSourceByte) bool {
		return b.literal || b.part != source[0].part
	})
}

// An offset of -1 means the option changes how the next argument is read.
func curlValue(arg string) (curlOperand, int) {
	switch {
	case arg == "--":
		return curlPositional, -1
	case strings.HasPrefix(arg, "--"):
		name, _, inline := strings.Cut(arg[2:], "=")
		start := -1
		if inline {
			start = len(name) + 3
		}
		if name == "user" || name == "proxy-user" {
			return curlAuthValue, start
		}
		if slices.Contains(curlLongOperands, name) {
			return curlOtherValue, start
		}
	case strings.HasPrefix(arg, "-"):
		for i := 1; i < len(arg); i++ {
			operand := curlOtherValue
			switch {
			case arg[i] == 'u' || arg[i] == 'U':
				operand = curlAuthValue
			case strings.IndexByte(curlShortOperands, arg[i]) < 0:
				continue
			}
			if i+1 == len(arg) {
				return operand, -1
			}
			return operand, i + 1
		}
	}
	return curlOption, 0
}

func isCurl(word string) bool {
	return word[strings.LastIndexByte(word, '/')+1:] == "curl" && !strings.Contains(word, "://")
}

// CurlArgv masks curl authentication in decoded arguments before shell quoting.
func CurlArgv(args []string) {
	if len(args) >= 2 && args[0] == "rtk" && args[1] == "proxy" {
		args = args[2:]
	}
	if len(args) == 0 || !isCurl(args[0]) {
		return
	}
	var next curlOperand
	for i, arg := range args[1:] {
		if start := next.password(arg, nil); start >= 0 {
			args[i+1] = arg[:start] + masked
		}
	}
}

const curlWordBreak = " \t\r\n;&|()<>`"

var shellAssignment = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]*=`)

// A command can start a shell segment or follow an introduction in evidence
// prose. Ordinary operands do not move the scanner back to command position.
type curlCommandPosition struct {
	canStart, shellOptions, outcomeProse bool
}

func (p *curlCommandPosition) advance(word string) {
	switch {
	case p.canStart && (word == "rtk" || word == "proxy" || word == "env" || word == "command" || word == "-" || shellAssignment.MatchString(word)):
		return
	case strings.HasPrefix(word, "-"):
		p.shellOptions = true
	}
	word = strings.ToLower(word)
	switch word {
	case "check", "outcome", "result", "status", "passed", "succeeded", "completed", "failed":
		p.outcomeProse = true
	}
	p.canStart = !p.shellOptions && introducesCommand(word, p.outcomeProse || p.canStart)
}

func introducesCommand(word string, prose bool) bool {
	if strings.HasSuffix(word, ":") {
		return true
	}
	switch word {
	case "from", "with":
		// These prepositions can be ordinary operands, as in
		// sort with curl -u a:b. Require an outcome or an introduction.
		return prose
	case "after", "before", "using", "via", "ran", "running", "executed", "invoked", "tested", "checked", "verified":
		return true
	}
	return false
}

func maskCurl(s string) string {
	var out strings.Builder
	var next curlOperand
	var outer byte
	position := curlCommandPosition{canStart: true}
	active, redirect, written := false, false, 0
	for i := 0; i < len(s); {
		if active {
			if end := redirectionEnd(s, i); end > i {
				i, redirect = end, true
				continue
			}
		}
		switch {
		case strings.HasPrefix(s[i:], "\\\n"):
			i += 2
		case s[i] == ' ' || s[i] == '\t':
			i++
		case outer != 0 && s[i] == outer:
			outer, active, redirect, next = 0, false, false, curlOption
			position = curlCommandPosition{}
			i++
		case active && s[i] == '#':
			end := strings.IndexAny(s[i:], "\r\n")
			if end < 0 {
				i = len(s)
			} else {
				i += end
			}
		case strings.IndexByte(curlWordBreak, s[i]) >= 0:
			active, redirect, next = false, false, curlOption
			position = curlCommandPosition{canStart: true}
			i++
		default:
			if !active && position.canStart && outer == 0 && (s[i] == '\'' || s[i] == '"') {
				word, _, end := curlWord(s, i+1, false, s[i])
				if isCurl(word) && end < len(s) && (s[end] == ' ' || s[end] == '\t') {
					outer, i, active = s[i], end, true
					continue
				}
			}
			word, source, end := curlWord(s, i, active, outer)
			i = end
			if !active {
				active = position.canStart && isCurl(word)
				position.advance(word)
				continue
			}
			if redirect {
				redirect = false
				continue
			}
			start := next.password(word, source)
			if start < 0 {
				continue
			}
			password := source[start:]
			out.WriteString(s[written:password[0].start])
			out.WriteString(masked)
			// Keep the quote delimiters between fragments of a shell word.
			written = password[0].end
			for _, b := range password[1:] {
				out.WriteString(s[written:b.start])
				written = b.end
			}
		}
	}
	if written == 0 {
		return s
	}
	out.WriteString(s[written:])
	return out.String()
}

// Redirections (including an adjacent file descriptor) do not supply curl
// arguments. Leave the target to the same word reader used for arguments.
func redirectionEnd(s string, start int) int {
	i := start
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	for _, op := range []string{"&>>", "<<<", "<<-", ">>", "<<", ">&", "<&", "&>", ">|", "<>", ">", "<"} {
		if strings.HasPrefix(s[i:], op) {
			return i + len(op)
		}
	}
	return start
}

type curlSourceByte struct {
	start, end, part int
	literal          bool
}

// Undo the enclosing prose quotation's escapes before reading shell syntax.
func curlByte(s string, i int, outer byte) (byte, int) {
	if outer == '"' && s[i] == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
		return s[i+1], 2
	}
	return s[i], 1
}

// Read a word and map its decoded bytes back to the source. The caller can
// replace a password without changing the username, quoting or other words.
func curlWord(s string, start int, active bool, outer byte) (string, []curlSourceByte, int) {
	var word strings.Builder
	var source []curlSourceByte
	var quote byte
	part := 0
	i := start
	for i < len(s) {
		b, width := curlByte(s, i, outer)
		switch {
		case quote == 0 && (outer != 0 && b == outer && width == 1 || strings.IndexByte(curlWordBreak, b) >= 0), !active && (b == '\r' || b == '\n'):
			return word.String(), source, i
		case quote != 0 && b == quote:
			quote = 0
			part++
			i += width
		case quote == 0 && (b == '\'' || b == '"') && (active || i == start || s[i-1] == '='):
			quote = b
			part++
			i += width
		default:
			from := i
			escaped := false
			i += width
			if b == '\\' && i < len(s) {
				next, nextWidth := curlByte(s, i, outer)
				if quote == 0 || quote == '"' && strings.IndexByte("$`\"\\\n", next) >= 0 {
					b, i, escaped = next, i+nextWidth, true
				}
			}
			if escaped && b == '\n' {
				continue
			}
			word.WriteByte(b)
			if active {
				source = append(source, curlSourceByte{start: from, end: i, part: part, literal: quote == '\'' || escaped})
			}
		}
	}
	return word.String(), source, i
}
