package slicer

import (
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

var inlineCommand = regexp.MustCompile("\x60[^\x60\\r\\n]+\x60")
var hostedCheck = regexp.MustCompile(`(?i)\b(?:github actions|github checks?|hosted (?:ci|workflow|pipeline)|ci-only|statuscheckrollup|check-runs|check-suites|workflow runs?|pipeline runs?|ci (?:job|run|workflow|check|status|pipeline|result|dashboard)|checks tab|gh\s+(?:run|workflow|api|pr|issue|release)\b|(?:ci|pipeline|workflow|checks)\s+(?:is |are )?(?:green|passing|passes|succeeds|success(?:ful)?)\b)`)
var tmpEvidence = regexp.MustCompile(`(?i)(?:^|[^\w.-])(?:\./)?tmp/`)

var vagueTarget = regexp.MustCompile(`(?i)^(?:verify|confirm|check|test|ensure|run|inspect)\s+(?:that\s+)?(?:everything|it|the changes?|the feature|the implementation|tests?|all tests|correctness)\s*(?:works?|passes?|correctly|as expected)?[.!]?$`)

const commandWrapper = `(?:(?:[\w./-]+/)?(?:env|timeout|command|rtk)(?:\s+(?:(?:-u|--unset|-s|--signal|-k|--kill-after)\s+\S+|-\S+|\w+=\S+|\d+(?:\.\d+)?[smhd]?))*\s+|\w+=\S+\s+)*`

var networkClient = regexp.MustCompile(`(?i)(?:^|[;|&(` + "`" + `\n])\s*(?:run\s+)?` + commandWrapper + `(?:[\w./-]+/)?(curl|wget|httpie|http|https|fetch|nc|ncat|ssh|scp|sftp)(?:[ \t]+|$)((?:'[^'\r\n]*'|"[^"\r\n]*"|[^'";|&()\x60\r\n])*)`)
var remoteAddress = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s` + "`" + `<>"']+`)
var localPath = regexp.MustCompile(`^(?:\./)?(?:[\w.@+-]+/)+(?:[\w.@*+-]+)?$|^[\w@+-]+(?:\.[\w@+-]+)+$`)
var ciVariable = regexp.MustCompile(`(?i)\$\{?(?:[A-Z0-9_]*CI(?:_|[A-Z0-9_]*(?:URL|HOST|TOKEN))|[A-Z0-9_]*(?:PIPELINE|WORKFLOW|BUILD)_(?:URL|HOST|TOKEN))`)
var commandPart = regexp.MustCompile(`(?:'[^'\r\n]*'|"[^"\r\n]*"|[^'";|&\r\n])+`)

const quotedArg = `'[^'\r\n]*'|"[^"\r\n]*"`
const argument = `(?:` + quotedArg + `|[^'"\s])+`

var shellArg = regexp.MustCompile(argument)
var shellQuote = regexp.MustCompile(quotedArg)
var outputRedirect = regexp.MustCompile(quotedArg + `|(?:[0-9]*>>?)\s*` + argument)
var sshHostname = regexp.MustCompile(`(?i)(?:^|\s)-o\s*["']?hostname(?:\s*=\s*|\s+)["']?([^\s"']+)`)

func validVerification(text string, checkout *os.Root) bool {
	text = strings.TrimSpace(text)
	if vagueTarget.MatchString(text) || remoteNetworkCommand(text) {
		return false
	}
	commands := inlineCommand.FindAllString(text, -1)
	quoted := len(commands) > 0
	if !quoted {
		commands = []string{text}
	}
	for _, command := range commands {
		if slices.ContainsFunc(commandPart.FindAllString(strings.Trim(command, "`"), -1), func(part string) bool {
			return concreteCommand(strings.TrimSpace(part), quoted)
		}) {
			return true
		}
	}
	if nonlocalEvidence(text, false) {
		return false
	}
	return slices.ContainsFunc(strings.Fields(text), func(word string) bool {
		name := strings.TrimRight(strings.Trim(word, "`\"'(),:;!?[]<>"), ".")
		if localPath.MatchString(name) {
			return true
		}
		if !commandName.MatchString(name) || !validPath(name) {
			return false
		}
		_, err := checkout.Stat(name)
		return err == nil
	})
}

func nonlocalEvidence(text string, command bool) bool {
	withoutURLs := remoteAddress.ReplaceAllString(text, "")
	hostedText := withoutURLs
	if command {
		hostedText = shellQuote.ReplaceAllString(hostedText, "")
	}
	return hostedCheck.MatchString(hostedText) || ciVariable.MatchString(text) || tmpEvidence.MatchString(withoutURLs)
}

func remoteNetworkCommand(text string) bool {
	for _, call := range networkClient.FindAllStringSubmatch(text, -1) {
		args := withoutOutputRedirects(call[2])
		if strings.Contains(args, "$") || !loopbackCommand(strings.ToLower(call[1]), args) {
			return true
		}
	}
	return false
}

func loopbackCommand(client, commandArgs string) bool {
	sshClient := client == "ssh" || client == "sftp" || client == "scp"
	override := ""
	if sshClient {
		for _, match := range sshHostname.FindAllStringSubmatch(commandArgs, -1) {
			if !loopbackAddress(match[1]) {
				return false
			}
			override = match[1]
		}
	}
	args := shellArg.FindAllString(commandArgs, -1)
	found := false
	for i := 0; i < len(args); i++ {
		arg := strings.Trim(args[i], "\"'")
		switch arg {
		case "-H", "-o", "-d", "-X", "--header", "--output", "--data", "--max-time", "--connect-timeout", "-m":
			i++
			continue
		}
		if sshClient && (arg == "-p" || arg == "-P" || arg == "-i" || arg == "-l") ||
			client == "wget" && arg == "-O" {
			i++
			continue
		}
		arg = strings.TrimPrefix(arg, "--url=")
		if strings.HasPrefix(arg, "-") {
			continue
		}
		address := arg
		if !strings.Contains(address, "://") {
			if client == "scp" {
				host, _, remote := strings.Cut(address, ":")
				if !remote || strings.Contains(host, "/") {
					continue
				}
				address = host
			}
		}
		if override == "" && !loopbackAddress(address) {
			return false
		}
		found = true
		switch client {
		case "ssh", "sftp", "nc", "ncat", "http", "https", "httpie":
			return true
		}
	}
	return found || client == "scp"
}

func loopbackAddress(address string) bool {
	if !strings.Contains(address, "://") {
		address = "//" + address
	}
	target, err := url.Parse(address)
	return err == nil && (strings.EqualFold(target.Hostname(), "localhost") || net.ParseIP(target.Hostname()).IsLoopback())
}

func withoutOutputRedirects(text string) string {
	return outputRedirect.ReplaceAllStringFunc(text, func(part string) string {
		if strings.HasPrefix(part, "'") || strings.HasPrefix(part, "\"") {
			return part
		}
		return " "
	})
}

var proseCheck = regexp.MustCompile(`(?i)^(?:verify|confirm|ensure|inspect|check|open|review|run|look)\b`)
var commandName = regexp.MustCompile(`^(?:\./)?[\w][\w./+-]*$`)
var standaloneCheck = regexp.MustCompile(`^(?:make|pytest|rspec|rubocop|ruff|golangci-lint|shellcheck|eslint|prettier)$`)
var commandAction = regexp.MustCompile(`^(?:test[s]?|build|lint|check|typecheck|vet|run|exec|diff|status|verify|format|fmt|validate|check-format|test-[\w-]+|[\w.-]+:[\w.-]+)$`)

func concreteCommand(text string, quoted bool) bool {
	text = withoutOutputRedirects(text)
	fields := strings.Fields(text)
	if len(fields) == 0 || !commandName.MatchString(fields[0]) || nonlocalEvidence(text, true) ||
		vagueTarget.MatchString(text) || !quoted && proseCheck.MatchString(text) {
		return false
	}
	_, lookupErr := exec.LookPath(fields[0])
	return lookupErr == nil || standaloneCheck.MatchString(fields[0]) || strings.HasPrefix(fields[0], "./") || networkClient.MatchString(text) ||
		quoted && len(fields) > 1 || slices.ContainsFunc(fields[1:], func(arg string) bool {
		return strings.HasPrefix(arg, "-") || localPath.MatchString(arg) || commandAction.MatchString(arg)
	})
}
