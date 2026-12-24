package pmprotocol

import (
	"html"
	"regexp"
	"slices"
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
	quotedResult        = regexp.MustCompile("(?m)^[ \\t]*(?:[-*] )?(?:`([^`\\n]+)`|<code>([^\\n]*?)</code>) *(?:[—–:] | - )([^ \\n][^\\n]*)$")
	reportedResult      = regexp.MustCompile(`(?im)^[ \t]*(?:[-*] )?([./\w-]+ +[^\n]+?)(?: *[:—–] +| +)((?:pass(?:ed)?|fail(?:ed)?|succeeded|exit (?:status |code )?[0-9]+)\b[^\n]*)$`)
	literalResult       = regexp.MustCompile(`(?ms)^Command\n\n<pre><code>(.*?)</code></pre>\n\nOutcome\n\n<pre><code>(.*?)</code></pre>$`)
	localArtifact       = regexp.MustCompile(`(?:^|[\s(\x60])(?:\./|/\S+/)?tmp/\S+`)
	bareArtifact        = regexp.MustCompile(`^(?:\./|/\S+/)?tmp/\S+$`)
	verificationHeading = regexp.MustCompile(`(?im)^(?:#{1,6} +(?:verification|tests?)\b[^\n]*|(?:verification|tests?) *(?::|$))`)
	nextHeading         = regexp.MustCompile(`(?m)^#{1,6} +`)
	leadMarkup          = regexp.MustCompile(`(?m)^ {0,3}\[[^\]\n]+\]:[^\n]*$|!\[[^\]\n]*\](?:\([^\n]*?\)|\[[^\]\n]*\])|<[^>\n]*>|^\s*\|.*$`)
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
	pairs, notes := submittedVerification(input)
	for _, pair := range pairs {
		if bareArtifact.MatchString(strings.Trim(pair.command, "`")) {
			return "", invalidPRBody("requires concrete verification commands and outcomes instead of tmp/ pointers")
		}
	}
	lead, evidence, tail = trimBodySection(lead), trimBodySection(evidence), trimBodySection(tail)
	if hasPointerOnlySection(lead) || (localArtifact.MatchString(tail) && !containsVerification(tail, nil)) {
		return "", invalidPRBody("requires concrete verification commands and outcomes instead of tmp/ pointers")
	}
	visibleEvidence := comment.ReplaceAllString(evidence, "")
	if evidence != "" && (strings.TrimSpace(visibleEvidence) == "" ||
		((len(pairs) > 0 || localArtifact.MatchString(visibleEvidence)) && !containsVerification(visibleEvidence, pairs))) {
		return "", invalidPRBody("requires each concrete verification command with its exact recorded outcome inside the drawer")
	}
	if evidence == "" {
		lead, evidence = wrapVerification(lead, pairs)
	}
	for _, note := range notes {
		literal := literalVerification(note)
		if !strings.Contains(evidence, literal) {
			evidence = trimBodySection(evidence + "\n\n" + literal)
		}
	}
	if len(pairs) == 0 && localArtifact.MatchString(html.UnescapeString(evidence)) && !containsVerification(evidence, nil) {
		return "", invalidPRBody("requires concrete verification commands and outcomes instead of tmp/ pointers")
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

	parts := []string{lead}
	if evidence != "" {
		parts = append(parts, verificationOpen+"\n\n"+evidence+"\n\n"+verificationClose)
	}
	if tail != "" {
		parts = append(parts, tail)
	}
	if external != "" {
		parts = append(parts, external)
	}
	return strings.Join(parts, "\n\n"), nil
}

func wrapVerification(lead string, pairs []verificationPair) (string, string) {
	heading := verificationHeading.FindStringIndex(maskLiteralMarkdown(lead))
	if heading == nil {
		return lead, formatVerification(pairs)
	}
	section := trimBodySection(lead[heading[1]:])
	if !containsVerification(section, pairs) {
		return lead, formatVerification(pairs)
	}
	return trimBodySection(lead[:heading[0]]), section
}

func splitPRBody(body string) (lead, evidence, tail string, err error) {
	tags := detailsTag.FindAllStringIndex(maskLiteralMarkdown(body), -1)
	if len(tags) == 0 {
		if strings.Contains(body, verificationOpen) {
			return "", "", "", invalidPRBody("requires a visible top-level Verification evidence drawer")
		}
		return body, "", "", nil
	}
	if len(tags) != 2 || body[tags[1][0]:tags[1][1]] != verificationClose {
		return "", "", "", invalidPRBody("requires one well-formed Verification evidence drawer")
	}
	lead, drawer := body[:tags[0][0]], body[tags[0][0]:tags[1][0]]
	tail = body[tags[1][1]:]
	evidence, ok := strings.CutPrefix(drawer, verificationOpen+"\n\n")
	if !ok || strings.TrimSpace(evidence) == "" || (lead != "" && !strings.HasSuffix(lead, "\n")) ||
		!strings.HasSuffix(evidence, "\n") || (tail != "" && !strings.HasPrefix(tail, "\n")) {
		return "", "", "", invalidPRBody("requires top-level Verification evidence markup on separate lines")
	}
	return lead, evidence, tail, nil
}

// trimBodySection removes separator lines without changing the Markdown
// indentation of the first content line.
func trimBodySection(section string) string {
	for first, rest, ok := strings.Cut(section, "\n"); ok && strings.TrimSpace(first) == ""; first, rest, ok = strings.Cut(section, "\n") {
		section = rest
	}
	for end := strings.LastIndexByte(section, '\n'); end >= 0 && strings.TrimSpace(section[end+1:]) == ""; end = strings.LastIndexByte(section, '\n') {
		section = section[:end]
	}
	return section
}

func hasPointerOnlySection(section string) bool {
	headings := maskLiteralMarkdown(section)
	for _, heading := range verificationHeading.FindAllStringIndex(headings, -1) {
		end := len(section)
		if next := nextHeading.FindStringIndex(headings[heading[1]:]); next != nil {
			end = heading[1] + next[0]
		}
		if localArtifact.MatchString(section[heading[0]:end]) && !containsVerification(section[heading[1]:end], nil) {
			return true
		}
	}
	return false
}

// fencedMarkdown replaces complete fenced blocks with blanks at their
// original offsets. Each block retains the exact command and the end offset
// so an adjacent outcome can be read without scanning inside the command.
func fencedMarkdown(markdown string) (string, []fencedCommand, bool) {
	plain := []byte(markdown)
	var blocks []fencedCommand
	var start, content, offset int
	var fence string
	for line := range strings.SplitAfterSeq(markdown, "\n") {
		match := fenceLine.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		switch {
		case match != nil && fence == "" && (match[1][0] != '`' || !strings.Contains(match[2], "`")):
			fence, start, content = match[1], offset, offset+len(line)
		case match != nil && fence != "" && strings.HasPrefix(match[1], fence) && strings.TrimSpace(match[2]) == "":
			end := offset + len(line)
			blocks = append(blocks, fencedCommand{strings.TrimSuffix(markdown[content:offset], "\n"), end})
			blankMarkdown(plain[start:end])
			fence = ""
		}
		offset += len(line)
	}
	return string(plain), blocks, fence == ""
}

type fencedCommand struct {
	text string
	end  int
}

func blankMarkdown(text []byte) {
	for i, b := range text {
		if b != '\n' {
			text[i] = ' '
		}
	}
}

func markdownProse(markdown string) (string, bool) {
	withoutFences, _, balanced := fencedMarkdown(markdown)
	for _, c := range comment.FindAllString(withoutFences, -1) {
		balanced = balanced && strings.HasSuffix(c, "-->")
	}
	return comment.ReplaceAllString(withoutFences, ""), balanced
}

var backtickRun = regexp.MustCompile("`+")

func maskLiteralMarkdown(markdown string) string {
	prose, _, _ := fencedMarkdown(markdown)
	mask := []byte(prose)
	for _, span := range comment.FindAllStringIndex(prose, -1) {
		blankMarkdown(mask[span[0]:span[1]])
	}
	ticks := backtickRun.FindAllIndex(mask, -1)
	for i := 0; i < len(ticks); i++ {
		open := ticks[i]
		for close := i + 1; close < len(ticks); close++ {
			end := ticks[close]
			if strings.Contains(string(mask[open[1]:end[0]]), "\n\n") {
				break
			}
			if end[1]-end[0] == open[1]-open[0] {
				blankMarkdown(mask[open[0]:end[1]])
				i = close
				break
			}
		}
	}
	return string(mask)
}

type verificationPair struct{ command, outcome string }

func submittedVerification(input *pyjson.Object) (pairs []verificationPair, notes []string) {
	for _, key := range []string{"submission_evidence", "verification"} {
		value := input.Get(key)
		if reviewprotocol.HasCommandEvidence(value) {
			evidence := Object(value)
			outcomes, _ := evidence.Get("outcomes").([]any)
			for i, item := range evidence.Get("commands").([]any) {
				if outcomes != nil {
					pairs = append(pairs, verificationPair{item.(string), outcomes[i].(string)})
				} else {
					pairs = append(pairs, verificationPair{Text(Object(item), "command"), Text(Object(item), "outcome")})
				}
			}
			continue
		}
		// Review verification is free-form. Keep prose that cannot be
		// split into an exact pair, including any qualification it carries.
		for _, item := range verificationEntries(value) {
			if parsed := reportedVerification(item); len(parsed) > 0 {
				pairs = append(pairs, parsed...)
			} else if pytext.Strip(item) != "" {
				notes = append(notes, item)
			}
		}
	}
	return pairs, notes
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
	rendered := reportedVerification(body)
	if len(pairs) == 0 {
		return slices.ContainsFunc(rendered, func(pair verificationPair) bool {
			return !localArtifact.MatchString(pair.command)
		})
	}
	for _, pair := range pairs {
		if !slices.Contains(rendered, pair) {
			return false
		}
	}
	return true
}

func reportedVerification(body string) []verificationPair {
	var pairs []verificationPair
	plain, fenced, _ := fencedMarkdown(body)
	for _, match := range literalResult.FindAllStringSubmatch(plain, -1) {
		pairs = append(pairs, verificationPair{html.UnescapeString(match[1]), html.UnescapeString(match[2])})
	}
	plain = literalResult.ReplaceAllString(plain, "")
	for _, match := range quotedResult.FindAllStringSubmatch(plain, -1) {
		command := match[1]
		if command == "" {
			command = html.UnescapeString(match[2])
		}
		pairs = append(pairs, verificationPair{command, html.UnescapeString(match[3])})
	}
	for _, match := range reportedResult.FindAllStringSubmatch(plain, -1) {
		pairs = append(pairs, verificationPair{strings.TrimSpace(match[1]), strings.TrimSpace(match[2])})
	}
	for _, block := range fenced {
		outcome := strings.TrimSpace(body[block.end:])
		outcome, _, _ = strings.Cut(outcome, "\n\n")
		if outcome != "" {
			pairs = append(pairs, verificationPair{block.text, outcome})
		}
	}
	return slices.DeleteFunc(pairs, func(pair verificationPair) bool {
		return bareArtifact.MatchString(strings.Trim(pair.command, "`")) ||
			(localArtifact.MatchString(pair.command) && !strings.ContainsAny(pair.command, " \t"))
	})
}

func literalVerification(text string) string {
	escaped := strings.NewReplacer("\n", "&#10;", "\r", "&#13;").Replace(html.EscapeString(text))
	return "<pre><code>" + escaped + "</code></pre>"
}

func formatVerification(pairs []verificationPair) string {
	var records []string
	for _, pair := range pairs {
		records = append(records, "Command\n\n"+literalVerification(pair.command)+
			"\n\nOutcome\n\n"+literalVerification(pair.outcome))
	}
	return strings.Join(records, "\n\n")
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
