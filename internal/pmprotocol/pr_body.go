package pmprotocol

import (
	"bytes"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	gfmhtml "github.com/yuin/goldmark/renderer/html"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	verificationSummary = "Verification evidence"
	supervisorHeading   = "Supervisor/human verifies these items before merge."
	residualHeading     = "Residual review findings filed for pre-release triage:"
)

func normalizePRBody(body string, input *pyjson.Object) (string, error) {
	badBody := func(reason string) (string, error) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, reason)
	}
	section, err := supervisorSection(input.Get("unverifiable_external"))
	if err != nil {
		return "", err
	}
	// Keep the runner-owned section verbatim and add it only after validation.
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	body = strings.TrimRight(body, "\n")
	if section != "" {
		body = strings.TrimSuffix(body, "\n\n"+section)
	}
	// Preserve leading indentation because it determines whether Markdown
	// interprets a fence or disclosure as markup or literal code.
	body = strings.TrimRight(body, " \t\n")
	want, err := submittedChecks(input)
	if err != nil {
		return badBody(err.Error())
	}
	layout, err := readPRBody(body)
	if err != nil {
		return badBody(err.Error())
	}
	if layout.supervisor {
		return badBody("open_pr must place the exact Supervisor section at the end of the body")
	}
	if !layout.lead {
		return badBody("open_pr requires a visible outcome lead before verification evidence")
	}
	synthesize := layout.drawer == nil && len(want) > 0
	if synthesize {
		body += "\n\n" + verificationDrawer(want)
	}
	if section != "" {
		body += "\n\n" + section
	}
	// Inspect the exact normalized body, including the synthesized drawer and
	// audit section. A fence or raw HTML block can change what renders.
	if synthesize || section != "" {
		layout, err = readPRBody(body)
		if err != nil {
			return badBody(err.Error())
		}
	}
	if section != "" && !layout.supervisor {
		return badBody("open_pr must render the Supervisor merge gate outside the verification drawer")
	}
	if layout.drawer != nil || len(want) > 0 {
		if err := verifyDrawer(layout.drawer, want); err != nil {
			return badBody(err.Error())
		}
	}
	return body, nil
}

func supervisorSection(value any) (string, error) {
	if !pyjson.Truthy(value) {
		return "", nil
	}
	values, ok := value.([]any)
	if !ok {
		return "", reviewprotocol.NewError(reviewprotocol.ClassTypeError, "external requirements must be iterable")
	}
	section := supervisorHeading
	for _, v := range values {
		s, ok := v.(string)
		if !ok {
			return "", reviewprotocol.NewError(reviewprotocol.ClassTypeError, "external requirement must be a string")
		}
		section += "\n- " + s
	}
	return section, nil
}

type prBodyLayout struct {
	lead, supervisor bool
	drawer           *html.Node
}

var prMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithRendererOptions(gfmhtml.WithUnsafe()),
)

// Render before checking structure so comments, fences, reference definitions,
// and inline code have the same role here as they do in the published Markdown.
func readPRBody(body string) (prBodyLayout, error) {
	marker := "pm-body-end"
	for strings.Contains(body, marker) {
		marker += "-"
	}
	var rendered bytes.Buffer
	if err := prMarkdown.Convert([]byte(body+"\n\n<div "+marker+"></div>\n"), &rendered); err != nil {
		return prBodyLayout{}, err
	}
	nodes, err := html.ParseFragment(&rendered, &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div})
	if err != nil {
		return prBodyLayout{}, err
	}
	var layout prBodyLayout
	atEnd := false
	for _, node := range nodes {
		if node.DataAtom == atom.Div && slices.Contains(node.Attr, html.Attribute{Key: marker}) {
			atEnd = true
			break
		}
		if node.DataAtom == atom.Details {
			if layout.drawer != nil || layout.supervisor || hiddenHTML(node) ||
				slices.ContainsFunc(node.Attr, func(a html.Attribute) bool { return a.Key == "open" }) {
				return prBodyLayout{}, fmt.Errorf("open_pr requires a single collapsed verification drawer before the audit sections")
			}
			layout.drawer = node
			continue
		}
		for child := range node.Descendants() {
			if child.DataAtom == atom.Details {
				return prBodyLayout{}, fmt.Errorf("open_pr verification drawer must be top-level")
			}
		}
		visible := strings.TrimSpace(evidenceText(node))
		if strings.HasPrefix(visible, supervisorHeading) {
			if layout.supervisor || visible != supervisorHeading {
				return prBodyLayout{}, fmt.Errorf("open_pr must render the Supervisor merge gate as a top-level section")
			}
			layout.supervisor = true
			continue
		}
		if strings.Contains(visible, supervisorHeading) || strings.Contains(visible, residualHeading) {
			return prBodyLayout{}, fmt.Errorf("open_pr audit sections must follow the verification drawer")
		}
		if layout.supervisor {
			continue
		}
		if pointerOnlyBlock(node) {
			return prBodyLayout{}, fmt.Errorf("open_pr verification must report commands and outcomes in the drawer instead of local artifact pointers")
		}
		if isVerificationHeading(node, visible) || slices.ContainsFunc(renderedChecks([]*html.Node{node}), func(check verificationCheck) bool {
			return check.command != "" || executedLead.MatchString(check.outcome)
		}) {
			return prBodyLayout{}, fmt.Errorf("open_pr verification evidence must be inside the drawer")
		}
		if layout.drawer == nil && hasLeadProse(node) {
			layout.lead = true
		}
	}
	if !atEnd {
		return prBodyLayout{}, fmt.Errorf("open_pr body ends inside an unclosed Markdown or HTML block")
	}
	return layout, nil
}

func hiddenHTML(node *html.Node) bool {
	switch node.DataAtom {
	case atom.Script, atom.Style, atom.Template:
		return true
	}
	return slices.ContainsFunc(node.Attr, func(a html.Attribute) bool {
		return a.Key == "hidden" || a.Key == "inert" || a.Key == "style"
	})
}

func evidenceText(node *html.Node) string {
	return renderedText(node, false)
}

func renderedText(node *html.Node, useLocalPaths bool) string {
	var text strings.Builder
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if hiddenHTML(n) || n.Type == html.CommentNode {
			return
		}
		if useLocalPaths {
			if path := localLink(n); path != "" {
				text.WriteString(path)
				return
			}
		}
		if n.Type == html.TextNode {
			text.WriteString(n.Data)
		}
		if n.DataAtom == atom.Br {
			text.WriteByte('\n')
		}
		for child := range n.ChildNodes() {
			visit(child)
		}
	}
	visit(node)
	return text.String()
}

func hasLeadProse(node *html.Node) bool {
	if hiddenHTML(node) {
		return false
	}
	switch node.DataAtom {
	case atom.P, atom.Li:
		for child := range node.ChildNodes() {
			if child.DataAtom != atom.Code && hasLeadProse(child) {
				return true
			}
		}
	case atom.Ul, atom.Ol, atom.Strong, atom.Em:
		return slices.ContainsFunc(collectChildren(node), hasLeadProse)
	case 0:
		return node.Type == html.TextNode && strings.ContainsFunc(node.Data, unicode.IsLetter)
	}
	return false
}

func isVerificationHeading(node *html.Node, visible string) bool {
	switch node.DataAtom {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return verificationHeading.MatchString(visible)
	}
	return false
}

var (
	verificationHeading = regexp.MustCompile(`(?i)^(?:(?:local|automated|manual) )?(?:verification|validation|tests?|checks?|testing)(?: (?:commands|results|evidence|logs|run))?\s*:?$`)
	localArtifact       = regexp.MustCompile(`^(?:\.{1,2}/)*/?tmp/\S+`)
	artifactPointer     = regexp.MustCompile(`!?\[[^\]]*\]\(<?((?:\./)?tmp/[^) >]+)>?\)`)
	artifactOnly        = regexp.MustCompile(`(?i)^(?:(?:see|refer|inspect|test|review|verification|validation|check|logs?|results?|output|evidence|report|artifacts?|saved|available|recorded|written|found|can|be|are|is|in|at|to|the)\b[\s:=-]*)*` + "`?" + `(?:\.{1,2}/)*/?tmp/[^\s` + "`" + `]+` + "`?" + `(?:[.!]| for (?:details|results|logs|evidence)\.?)?$`)
	checkResult         = regexp.MustCompile(`(?i)\b(pass(?:ed|es)?|ok|fail(?:ed|ure|ures)?|succeeded|successful(?:ly)?|exit(?:ed)?(?: code| status)? [0-9]+|returned|reported|produced|observed|showed|completed|green|clean|zero|no (?:errors|failures|diagnostics)|without (?:errors|failures|diagnostics))\b`)
	outcomeLead         = regexp.MustCompile(`(?i)^(?:before|after):`)
	executedLead        = regexp.MustCompile(`(?i)^(?:i |we |reviewer )?(?:ran|executed|tested|checked|invoked|verified)\b`)
	executedCheck       = regexp.MustCompile(`(?i)\b(ran|running|executed|tested|checked|invoked|verified)\b`)
	pendingCheck        = regexp.MustCompile(`(?i)\b(not (?:yet )?(?:run|executed|tested|verified)|pending|will (?:need to |have to )?run|should run|(?:need|required|left|yet|plan) to run|to be (?:run|verified)|must run)\b|^\s*(?:[-*]\s*)?(?:(?:please|then|still)\s+)?(?:run|rerun|repeat|verify|check|todo|pending|will|should|must|need)\b`)
	reviewClauses       = regexp.MustCompile(`(?i)([.!?;])[ \t]+((?:please |then |still )?(?:run|rerun|repeat|verify|check|todo|pending|will|should|must|need|not yet)\b)`)
	pairDivider         = regexp.MustCompile(`\s+(?:—|–|->|→|-)\s+|:\s+`)
)

func onlyArtifact(value string) bool {
	value = artifactPointer.ReplaceAllString(value, "$1")
	return artifactOnly.MatchString(strings.Trim(value, " `"))
}

func localLink(node *html.Node) string {
	if node.DataAtom == atom.A {
		for _, a := range node.Attr {
			if a.Key == "href" {
				if path, err := url.PathUnescape(a.Val); err == nil && localArtifact.MatchString(path) {
					return path
				}
			}
		}
	}
	return ""
}

func pointerOnlyBlock(node *html.Node) bool {
	if !hiddenHTML(node) {
		switch node.DataAtom {
		case atom.P, atom.Li, atom.Pre, 0:
			if onlyArtifact(strings.TrimSpace(renderedText(node, true))) {
				return true
			}
		}
		for child := range node.ChildNodes() {
			if child.Type == html.ElementNode && pointerOnlyBlock(child) {
				return true
			}
		}
	}
	return false
}

type verificationCheck struct {
	command, outcome string
}

func submittedChecks(input *pyjson.Object) ([]verificationCheck, error) {
	var checks []verificationCheck
	evidence := Object(input.Get("submission_evidence"))
	if pyjson.Truthy(evidence.Get("commands")) {
		if !reviewprotocol.HasCommandEvidence(evidence) {
			return nil, fmt.Errorf("open_pr requires an outcome for each submitted verification command")
		}
		commands := evidence.Get("commands").([]any)
		outcomes, _ := evidence.Get("outcomes").([]any)
		for i, entry := range commands {
			command, outcome := Text(Object(entry), "command"), Text(Object(entry), "outcome")
			if outcomes != nil {
				command, outcome = entry.(string), outcomes[i].(string)
			}
			if onlyArtifact(command) || onlyArtifact(outcome) {
				return nil, fmt.Errorf("open_pr submitted verification requires a concrete command and outcome")
			}
			checks = append(checks, verificationCheck{strings.TrimSpace(command), strings.TrimSpace(outcome)})
		}
	}
	reviews, _ := input.Get("verification").([]any)
	for _, entry := range reviews {
		statement, _ := entry.(string)
		// Review records are prose and may mix completed and future checks.
		// Preserve each completed statement, including those in mixed entries.
		for line := range strings.SplitSeq(reviewClauses.ReplaceAllString(statement, "$1\n$2"), "\n") {
			line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
			if completedStatement(line) {
				checks = append(checks, verificationCheck{outcome: line})
			}
		}
	}
	return checks, nil
}

func completedStatement(line string) bool {
	if pendingCheck.MatchString(line) || !checkResult.MatchString(line) {
		return false
	}
	return executedCheck.MatchString(line) || strings.Contains(line, "`") || pairDivider.MatchString(line)
}

func verificationDrawer(checks []verificationCheck) string {
	var drawer strings.Builder
	drawer.WriteString("<details>\n<summary>" + verificationSummary + "</summary>\n\n")
	for _, check := range checks {
		record := check.outcome
		if check.command != "" {
			record = "Command: " + check.command + "\nOutcome: " + check.outcome
		}
		fence := "```"
		for strings.Contains(record, fence) {
			fence += "`"
		}
		fmt.Fprintf(&drawer, "%s\n%s\n%s\n\n", fence, record, fence)
	}
	drawer.WriteString("</details>")
	return drawer.String()
}

func collectChildren(node *html.Node) []*html.Node {
	return slices.Collect(node.ChildNodes())
}

func verifyDrawer(drawer *html.Node, want []verificationCheck) error {
	if drawer == nil {
		return fmt.Errorf("open_pr is missing the verification evidence drawer")
	}
	var content []*html.Node
	for child := range drawer.ChildNodes() {
		if child.Type == html.ElementNode || strings.TrimSpace(evidenceText(child)) != "" {
			content = append(content, child)
		}
	}
	if len(content) < 2 || content[0].DataAtom != atom.Summary || evidenceText(content[0]) != verificationSummary {
		return fmt.Errorf("open_pr drawer requires the Verification evidence summary and concrete evidence")
	}
	for _, child := range content[1:] {
		if child.DataAtom == atom.Details || child.DataAtom == atom.Summary {
			return fmt.Errorf("open_pr requires a single verification drawer")
		}
		for n := range child.Descendants() {
			if n.DataAtom == atom.Details || n.DataAtom == atom.Summary {
				return fmt.Errorf("open_pr requires a single verification drawer")
			}
		}
		if child.DataAtom != atom.Pre && (strings.Contains(evidenceText(child), supervisorHeading) ||
			strings.Contains(evidenceText(child), residualHeading)) {
			return fmt.Errorf("open_pr audit sections must follow the verification drawer")
		}
	}
	actual := renderedChecks(content[1:])
	if len(actual) == 0 {
		return fmt.Errorf("open_pr verification drawer requires concrete commands and outcomes")
	}
	for _, check := range want {
		if !slices.Contains(actual, check) {
			return fmt.Errorf("open_pr drawer must preserve each submitted verification command with its recorded outcome")
		}
	}
	// A correct record cannot make a second, conflicting outcome acceptable.
	if slices.ContainsFunc(want, func(check verificationCheck) bool { return check.command != "" }) {
		for _, check := range actual {
			if !slices.Contains(want, check) {
				return fmt.Errorf("open_pr drawer contains a command or outcome absent from the submitted verification")
			}
		}
	}
	return nil
}

func renderedChecks(nodes []*html.Node) []verificationCheck {
	var checks []verificationCheck
	for i, node := range nodes {
		if hiddenHTML(node) {
			continue
		}
		switch node.DataAtom {
		case atom.Ul, atom.Ol:
			checks = append(checks, renderedChecks(collectChildren(node))...)
		case atom.Li, atom.P, atom.Pre:
			value := strings.TrimSpace(renderedText(node, true))
			command, outcome := "", ""
			if first, ok := strings.CutPrefix(value, "Command: "); ok {
				command, outcome, _ = strings.Cut(first, "\nOutcome: ")
			} else if code := node.FirstChild; code != nil && code.DataAtom == atom.Code && node.DataAtom != atom.Pre {
				command = evidenceText(code)
				remainder := strings.TrimPrefix(value, command)
				if divider := pairDivider.FindStringIndex(remainder); divider != nil && divider[0] == 0 {
					outcome = remainder[divider[1]:]
				} else if checkResult.MatchString(remainder) {
					outcome = strings.TrimSpace(remainder)
					if strings.HasPrefix(outcome, "(") && strings.HasSuffix(outcome, ")") {
						outcome = outcome[1 : len(outcome)-1]
					}
				}
			} else if node.DataAtom == atom.Pre && i+1 < len(nodes) && nodes[i+1].DataAtom == atom.P {
				command, outcome = value, renderedText(nodes[i+1], true)
				if !checkResult.MatchString(outcome) {
					outcome = ""
				}
			} else if node.DataAtom == atom.Li && !executedLead.MatchString(value) && !outcomeLead.MatchString(value) {
				if divider := pairDivider.FindStringIndex(value); divider != nil && checkResult.MatchString(value[divider[1]:]) {
					command, outcome = value[:divider[0]], value[divider[1]:]
				}
			}
			command, outcome = strings.TrimSpace(command), strings.TrimSpace(outcome)
			if command != "" && outcome != "" && !onlyArtifact(command) &&
				!onlyArtifact(outcome) {
				checks = append(checks, verificationCheck{command, outcome})
			} else if command == "" && completedStatement(value) && !onlyArtifact(value) {
				checks = append(checks, verificationCheck{outcome: value})
			}
		}
	}
	return checks
}
