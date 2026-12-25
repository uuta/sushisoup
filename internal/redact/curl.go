package redact

import (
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
	// A shell-escaped dollar sign is literal even in a variable-shaped value.
	if variable.MatchString(password) && (source == nil || source[start].end-source[start].start == 1) {
		return -1
	}
	return start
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

func maskCurl(s string) string {
	var out strings.Builder
	var next curlOperand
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
		case active && s[i] == '#':
			end := strings.IndexAny(s[i:], "\r\n")
			if end < 0 {
				i = len(s)
			} else {
				i += end
			}
		case strings.IndexByte(curlWordBreak, s[i]) >= 0:
			active, redirect, next = false, false, curlOption
			i++
		default:
			word, source, end := curlWord(s, i, active)
			i = end
			if !active {
				// Evidence can introduce an invocation in ordinary prose.
				active = isCurl(word)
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

type curlSourceByte struct{ start, end int }

// Read a word and map its decoded bytes back to the source. The caller can
// replace a password without changing the username, quoting or other words.
func curlWord(s string, start int, active bool) (string, []curlSourceByte, int) {
	var word strings.Builder
	var source []curlSourceByte
	var quote byte
	i := start
	for i < len(s) {
		b := s[i]
		switch {
		case quote == 0 && strings.IndexByte(curlWordBreak, b) >= 0, !active && (b == '\r' || b == '\n'):
			return word.String(), source, i
		case quote != 0 && b == quote:
			quote = 0
			i++
		case quote == 0 && (b == '\'' || b == '"') && (active || i == start || s[i-1] == '='):
			quote = b
			i++
		default:
			from := i
			if b == '\\' && i+1 < len(s) && (quote == 0 || quote == '"' && strings.IndexByte("$`\"\\\n", s[i+1]) >= 0) {
				i++
				b = s[i]
				if b == '\n' {
					i++
					continue
				}
			}
			word.WriteByte(b)
			i++
			if active {
				source = append(source, curlSourceByte{from, i})
			}
		}
	}
	return word.String(), source, i
}
