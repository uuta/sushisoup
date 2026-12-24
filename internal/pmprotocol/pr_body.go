package pmprotocol

import (
	"html"
	"regexp"
	"strings"
	"unicode"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const (
	verificationOpen     = "<details>\n<summary>Verification evidence</summary>"
	verificationClose    = "</details>"
	externalHeading      = "Supervisor/human verifies these items before merge."
	residualIssueHeading = "Residual review findings filed for pre-release triage:"
)

var (
	detailsTag          = regexp.MustCompile(`(?i)</?details\b[^>]*>`)
	comment             = regexp.MustCompile(`(?s)<!--.*?(?:-->|$)`)
	fenceLine           = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	quotedResult        = regexp.MustCompile("(?m)^[ \\t]*(?:[-*] )?`([^`\\n]+)` *(?:[—–:] | - )([^ \\n][^\\n]*)$")
	reportedResult      = regexp.MustCompile(`(?im)^[ \t]*(?:[-*] )?([./\w-]+ +[^\n]+?)(?: *[:—–] +| +)((?:pass(?:ed)?|fail(?:ed)?|succeeded|exit (?:status |code )?[0-9]+)\b[^\n]*)$`)
	localArtifact       = regexp.MustCompile(`(?:^|[\s(\x60])(?:\./|/\S+/)?tmp/\S+`)
	bareArtifact        = regexp.MustCompile(`^(?:\./|/\S+/)?tmp/\S+$`)
	verificationHeading = regexp.MustCompile(`(?im)^(?:#{1,6} +)?(?:verification(?: evidence)?|tests?)(?: *$|:)`)
	leadMarkup          = regexp.MustCompile(`(?m)!\[[^\]\n]*\]\([^\n]*?\)|<[^>\n]*>|^\s*\|.*$`)
)

func invalidPRBody(message string) error {
	return reviewprotocol.NewError(reviewprotocol.ClassValueError, "open_pr "+message)
}

func preparePRBody(body string, input *pyjson.Object) (string, error) {
	external, err := externalPRSection(input.Get("unverifiable_external"))
	if err != nil {
		return "", err
	}
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	if external != "" {
		body = strings.ReplaceAll(body, external, "")
	}
	if strings.Contains(body, externalHeading) || strings.Contains(body, residualIssueHeading) {
		return "", invalidPRBody("requires runner-owned audit sections to be kept verbatim outside the verification drawer")
	}

	lead, evidence, tail, err := splitPRBody(body)
	if err != nil {
		return "", err
	}
	pairs := submittedVerification(input)
	for _, pair := range pairs {
		if bareArtifact.MatchString(strings.Trim(pair.command, "`")) {
			return "", invalidPRBody("requires concrete verification commands and outcomes instead of tmp/ pointers")
		}
	}
	if evidence == "" {
		if heading := verificationHeading.FindStringIndex(lead); heading != nil {
			evidence = lead[heading[1]:]
			lead = lead[:heading[0]]
		}
		if !containsVerification(evidence, pairs) {
			if localArtifact.MatchString(evidence) {
				return "", invalidPRBody("requires concrete verification commands and outcomes instead of tmp/ pointers")
			}
			evidence = strings.TrimSpace(evidence + "\n\n" + formatVerification(pairs))
		}
	}

	visibleLead, balancedLead := markdownProse(lead)
	_, balancedDrawer := markdownProse(evidence)
	_, balancedTail := markdownProse(tail)
	if !balancedLead || !balancedDrawer || !balancedTail {
		return "", invalidPRBody("requires closed Markdown fences and comments around the verification drawer and audit sections")
	}
	if !strings.ContainsFunc(leadMarkup.ReplaceAllString(visibleLead, ""), func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsNumber(r)
	}) {
		return "", invalidPRBody("requires visible lead text before the verification drawer")
	}
	if evidence != "" {
		visibleEvidence := strings.TrimSpace(comment.ReplaceAllString(evidence, ""))
		needsConcreteEvidence := len(pairs) > 0 || localArtifact.MatchString(visibleEvidence)
		if visibleEvidence == "" || (needsConcreteEvidence && !containsVerification(visibleEvidence, pairs)) {
			return "", invalidPRBody("requires concrete verification commands and outcomes inside the drawer")
		}
	}

	parts := []string{pytext.Strip(lead)}
	if evidence != "" {
		parts = append(parts, verificationOpen+"\n\n"+strings.TrimSpace(evidence)+"\n\n"+verificationClose)
	}
	if strings.TrimSpace(tail) != "" {
		parts = append(parts, strings.TrimSpace(tail))
	}
	if external != "" {
		parts = append(parts, external)
	}
	return strings.Join(parts, "\n\n"), nil
}

func splitPRBody(body string) (lead, evidence, tail string, err error) {
	tags := detailsTag.FindAllStringIndex(body, -1)
	if len(tags) == 0 {
		return body, "", "", nil
	}
	if len(tags) != 2 || body[tags[1][0]:tags[1][1]] != verificationClose {
		return "", "", "", invalidPRBody("requires one well-formed Verification evidence drawer")
	}
	lead, drawer := body[:tags[0][0]], body[tags[0][0]:tags[1][0]]
	tail = body[tags[1][1]:]
	evidence, ok := strings.CutPrefix(drawer, verificationOpen+"\n\n")
	if !ok || (lead != "" && !strings.HasSuffix(lead, "\n")) ||
		!strings.HasSuffix(evidence, "\n") || (tail != "" && !strings.HasPrefix(tail, "\n")) {
		return "", "", "", invalidPRBody("requires top-level Verification evidence markup on separate lines")
	}
	return lead, evidence, tail, nil
}

func markdownProse(markdown string) (string, bool) {
	for _, c := range comment.FindAllString(markdown, -1) {
		if !strings.HasSuffix(c, "-->") {
			return "", false
		}
	}
	var prose strings.Builder
	var fence string
	for line := range strings.SplitSeq(comment.ReplaceAllString(markdown, ""), "\n") {
		match := fenceLine.FindStringSubmatch(line)
		switch {
		case match != nil && fence == "":
			fence = match[1]
		case match != nil && strings.HasPrefix(match[1], fence) && strings.TrimSpace(match[2]) == "":
			fence = ""
		case fence == "":
			prose.WriteString(line + "\n")
		}
	}
	return prose.String(), fence == ""
}

type verificationPair struct{ command, outcome string }

func submittedVerification(input *pyjson.Object) []verificationPair {
	var pairs []verificationPair
	for _, key := range []string{"submission_evidence", "verification"} {
		value := input.Get(key)
		if reviewprotocol.HasCommandEvidence(value) {
			evidence := Object(value)
			outcomes, _ := evidence.Get("outcomes").([]any)
			for i, item := range evidence.Get("commands").([]any) {
				if outcomes != nil {
					pairs = append(pairs, verificationPair{pytext.Strip(item.(string)), pytext.Strip(outcomes[i].(string))})
				} else {
					pairs = append(pairs, verificationPair{pytext.Strip(Text(Object(item), "command")), pytext.Strip(Text(Object(item), "outcome"))})
				}
			}
			continue
		}
		// Review verification entries are prose and may describe pending
		// checks. Recover only entries that report a command and outcome.
		for _, item := range verificationEntries(value) {
			pairs = append(pairs, reportedVerification(item)...)
		}
	}
	return pairs
}

func verificationEntries(value any) []string {
	switch v := value.(type) {
	case string:
		return []string{v}
	case []any:
		var entries []string
		for _, entry := range v {
			if line, ok := entry.(string); ok {
				entries = append(entries, line)
			}
		}
		return entries
	}
	return nil
}

func containsVerification(body string, pairs []verificationPair) bool {
	if len(pairs) == 0 {
		return len(reportedVerification(body)) > 0
	}
	decoded := html.UnescapeString(body)
	for _, pair := range pairs {
		if !containsEvidenceText(body, decoded, pair.command) || !containsEvidenceText(body, decoded, pair.outcome) {
			return false
		}
	}
	return true
}

func containsEvidenceText(raw, decoded, text string) bool {
	return strings.Contains(raw, text) || strings.Contains(decoded, text)
}

func reportedVerification(body string) []verificationPair {
	var pairs []verificationPair
	for _, pattern := range []*regexp.Regexp{quotedResult, reportedResult} {
		for _, match := range pattern.FindAllStringSubmatch(body, -1) {
			if !localArtifact.MatchString(match[1]) {
				pairs = append(pairs, verificationPair{strings.TrimSpace(match[1]), strings.TrimSpace(match[2])})
			}
		}
	}
	return pairs
}

func formatVerification(pairs []verificationPair) string {
	var lines []string
	for _, pair := range pairs {
		lines = append(lines, "- <code>"+html.EscapeString(pair.command)+"</code> — "+html.EscapeString(pair.outcome))
	}
	return strings.Join(lines, "\n")
}

func externalPRSection(value any) (string, error) {
	if !pyjson.Truthy(value) {
		return "", nil
	}
	values, ok := value.([]any)
	if !ok {
		return "", reviewprotocol.NewError(reviewprotocol.ClassTypeError, "external requirements must be iterable")
	}
	section := externalHeading
	for _, v := range values {
		s, ok := v.(string)
		if !ok {
			return "", reviewprotocol.NewError(reviewprotocol.ClassTypeError, "external requirement must be a string")
		}
		section += "\n- " + s
	}
	return section, nil
}
