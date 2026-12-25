package pmprotocol

import (
	"bytes"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyshlex"
	"github.com/uuta/sushisoup/internal/redact"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	gfmhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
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
	// Preserve leading indentation because it determines whether Markdown
	// interprets a fence or disclosure as markup or literal code.
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	body = redact.Credentials(strings.TrimRight(body, " \t\n"))
	checks, err := submittedChecks(input)
	if err != nil {
		return badBody(err.Error())
	}
	layout, err := readPRBody(body, false, checks...)
	if err != nil {
		return badBody(err.Error())
	}
	if !layout.lead {
		return badBody("open_pr requires a visible outcome lead before verification evidence")
	}
	if layout.supervisor && section == "" {
		return badBody("open_pr Supervisor criteria must come from unverifiable_external")
	}

	// Submitted evidence is authoritative. The model can omit the drawer or
	// paraphrase a result, but its wording never replaces the recorded checks.
	buildDrawer := len(checks) > 0
	stripDrawer := buildDrawer && layout.drawer != nil
	if stripDrawer || layout.supervisor {
		start, ok := modelAuditStart(layout.markdown, body, stripDrawer)
		if !ok {
			return badBody("open_pr cannot locate the model's verification or Supervisor section")
		}
		body = strings.TrimRight(body[:start], " \t\n")
	}
	if buildDrawer {
		body += "\n\n" + verificationDrawer(checks)
	}
	if section != "" {
		body += "\n\n" + section
	}
	if buildDrawer || section != "" {
		layout, err = readPRBody(body, buildDrawer, checks...)
		if err != nil {
			return badBody(err.Error())
		}
	}
	if !layout.lead || section != "" && !layout.supervisor {
		return badBody("open_pr must render its outcome and Supervisor criteria outside the verification drawer")
	}
	if buildDrawer && layout.drawer == nil {
		return badBody("open_pr is missing the verification evidence drawer")
	}
	if !buildDrawer && layout.drawer != nil {
		return badBody("open_pr verification drawer requires recorded commands and outcomes")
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
	return literalAuditHTML(section), nil
}

// Escape raw HTML while leaving Markdown links and code spans intact.
func literalAuditHTML(section string) string {
	source := []byte(section)
	var escaped strings.Builder
	start := 0
	write := func(segment text.Segment) {
		escaped.Write(source[start:segment.Start])
		escaped.WriteString(strings.ReplaceAll(string(source[segment.Start:segment.Stop]), "<", "&lt;"))
		start = segment.Stop
	}
	doc := prMarkdown.Parser().Parse(text.NewReader(source))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var segments *text.Segments
		switch n := n.(type) {
		case *ast.RawHTML:
			segments = n.Segments
		case *ast.HTMLBlock:
			segments = n.Lines()
		default:
			return ast.WalkContinue, nil
		}
		for i := range segments.Len() {
			write(segments.At(i))
		}
		if block, ok := n.(*ast.HTMLBlock); ok && block.HasClosure() {
			write(block.ClosureLine)
		}
		return ast.WalkContinue, nil
	})
	escaped.Write(source[start:])
	return escaped.String()
}

type prBodyLayout struct {
	lead, supervisor bool
	drawer           *html.Node
	markdown         ast.Node
}

var prMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithRendererOptions(gfmhtml.WithUnsafe()),
)

// Render before checking structure so comments, fences, reference definitions,
// and inline code have the same role here as they do in the published Markdown.
func readPRBody(body string, generatedDrawer bool, checks ...verificationCheck) (prBodyLayout, error) {
	marker := "pm-body-end"
	for strings.Contains(body, marker) {
		marker += "-"
	}
	source := []byte(body + "\n\n<div " + marker + "></div>\n")
	doc := prMarkdown.Parser().Parse(text.NewReader(source))
	var rendered bytes.Buffer
	if err := prMarkdown.Renderer().Render(&rendered, source, doc); err != nil {
		return prBodyLayout{}, fmt.Errorf("open_pr body must render as Markdown")
	}
	root, err := prHTMLTree(&rendered)
	if err != nil {
		return prBodyLayout{}, err
	}
	layout := prBodyLayout{markdown: doc}
	atEnd := false
	for node := range root.ChildNodes() {
		if node.DataAtom == atom.Div && slices.Contains(node.Attr, html.Attribute{Key: marker}) {
			atEnd = true
			break
		}
		// The runner masks each record before rendering its own drawer.
		if !layout.supervisor && !(generatedDrawer && node.DataAtom == atom.Details) && credentialInRenderedEvidence(node) {
			return prBodyLayout{}, fmt.Errorf("open_pr body contains a credential in rendered text or a link")
		}
		if node.DataAtom == atom.Details {
			if layout.drawer != nil || layout.supervisor || hiddenHTML(node) ||
				slices.ContainsFunc(node.Attr, func(a html.Attribute) bool { return a.Key == "open" }) {
				return prBodyLayout{}, fmt.Errorf("open_pr requires a single collapsed verification drawer before the audit sections")
			}
			if err := verifyDrawerShape(node); err != nil {
				return prBodyLayout{}, err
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
		if isSupervisorLabel(visible) {
			if layout.supervisor {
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
		if isVerificationHeading(node, visible) || looseVerification(node, checks) {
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

// The contract puts the model's optional audit content after the lead and
// visuals. Use the same Markdown tree to locate the start of that tail in
// the original source, so fenced examples and screenshot URLs remain intact.
func modelAuditStart(doc ast.Node, body string, stripDrawer bool) (int, bool) {
	source := []byte(body)
	for node := doc.FirstChild(); node != nil; node = node.NextSibling() {
		lines := node.Lines()
		if lines.Len() == 0 {
			continue
		}
		start := lines.At(0).Start
		if start >= len(source) {
			break
		}
		if isModelAuditBlock(node, source, stripDrawer) {
			return strings.LastIndexByte(body[:start], '\n') + 1, true
		}
	}
	return 0, false
}

func isModelAuditBlock(node ast.Node, source []byte, stripDrawer bool) bool {
	if stripDrawer {
		block, ok := node.(*ast.HTMLBlock)
		if !ok {
			return false
		}
		tokenizer := html.NewTokenizer(bytes.NewReader(bytes.TrimSpace(block.Text(source))))
		return tokenizer.Next() == html.StartTagToken && tokenizer.Token().DataAtom == atom.Details
	}
	switch node.Kind() {
	case ast.KindHeading, ast.KindParagraph, ast.KindHTMLBlock:
		var rendered bytes.Buffer
		if err := prMarkdown.Renderer().Render(&rendered, source, node); err != nil {
			return false
		}
		root, err := prHTMLTree(&rendered)
		if err == nil {
			for child := range root.ChildNodes() {
				if isSupervisorLabel(evidenceText(child)) {
					return true
				}
			}
		}
	}
	return false
}

func isSupervisorLabel(value string) bool {
	return strings.EqualFold(strings.TrimRight(strings.TrimSpace(value), ".:"), strings.TrimSuffix(supervisorHeading, "."))
}

// Goldmark renders balanced block markup. Tokenize it and require explicit
// nesting for raw HTML instead of running HTML's general tree-repair algorithm
// on model output. A malformed block cannot relocate the appended audit
// sections or keep the PM worker in ParseFragment.
func prHTMLTree(rendered io.Reader) (*html.Node, error) {
	tokens := html.NewTokenizer(rendered)
	root := &html.Node{Type: html.DocumentNode}
	parent := root
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			if tokens.Err() == io.EOF && parent == root {
				return root, nil
			}
			return nil, fmt.Errorf("open_pr body ends inside an unclosed Markdown or HTML block")
		}
		token := tokens.Token()
		switch kind {
		case html.TextToken:
			parent.AppendChild(&html.Node{Type: html.TextNode, Data: token.Data})
		case html.StartTagToken, html.SelfClosingTagToken:
			void := voidPRTag(token.Data)
			if kind == html.SelfClosingTagToken && !void {
				return nil, fmt.Errorf("open_pr body contains an invalid self-closing HTML tag")
			}
			node := &html.Node{Type: html.ElementNode, Data: token.Data, DataAtom: token.DataAtom, Attr: token.Attr}
			parent.AppendChild(node)
			if !void {
				parent = node
			}
		case html.EndTagToken:
			if parent == root || parent.Data != token.Data {
				return nil, fmt.Errorf("open_pr body contains an unmatched HTML closing tag")
			}
			parent = parent.Parent
		}
	}
}

func voidPRTag(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	default:
		return false
	}
}

// Markdown or character references can split credential syntax that does
// not appear literally in the source. Check the same rendered tree used for
// body validation so those forms fail closed instead of reaching GitHub.
func credentialInRenderedEvidence(node *html.Node) bool {
	text, proseBoundaries := readRenderedText(node, credentialText)
	if redact.HasRenderedCredentials(text, proseBoundaries) {
		return true
	}
	checkLink := func(n *html.Node) bool {
		for _, attr := range n.Attr {
			if attr.Key == "href" || attr.Key == "src" {
				link, err := url.PathUnescape(attr.Val)
				if err == nil && redact.Credentials(link) != link {
					return true
				}
			}
		}
		return false
	}
	if checkLink(node) {
		return true
	}
	for child := range node.Descendants() {
		if checkLink(child) {
			return true
		}
	}
	return false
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
	return renderedText(node, visibleText)
}

type renderedTextMode int

const (
	visibleText renderedTextMode = iota
	localPathText
	credentialText
)

var proseAfterCode = regexp.MustCompile(`^([\s\p{Z}\x{0085}]+\pL+)[.!?,;:\p{Pe}\p{Pf}]*(?:[\s\p{Z}\x{0085}]|$)`)

func renderedText(node *html.Node, mode renderedTextMode) string {
	text, _ := readRenderedText(node, mode)
	return text
}

func readRenderedText(node *html.Node, mode renderedTextMode) (string, []int) {
	var text strings.Builder
	type codeEnd struct{ offset, plainLength int }
	var codeEnds []codeEnd
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if hiddenHTML(n) || n.Type == html.CommentNode {
			return
		}
		if mode == localPathText {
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
		if next := n.NextSibling; mode == credentialText && n.DataAtom == atom.Code && next != nil && next.Type == html.TextNode {
			codeEnds = append(codeEnds, codeEnd{text.Len(), len(next.Data)})
		}
	}
	visit(node)
	joined := text.String()
	var proseBoundaries []int
	for _, end := range codeEnds {
		// Check the joined text so markup cannot hide a continuation of the word.
		if match := proseAfterCode.FindStringSubmatchIndex(joined[end.offset:]); match != nil && match[3] <= end.plainLength {
			proseBoundaries = append(proseBoundaries, end.offset)
		}
	}
	return joined, proseBoundaries
}

func hasLeadProse(node *html.Node) bool {
	if hiddenHTML(node) {
		return false
	}
	switch node.DataAtom {
	case atom.P, atom.Li, atom.Ul, atom.Ol, atom.Strong, atom.Em:
		for child := range node.ChildNodes() {
			if child.DataAtom != atom.Code && hasLeadProse(child) {
				return true
			}
		}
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
	outcomeLead         = regexp.MustCompile(`(?i)^(?:before|after)\s*[:,—–-]`)
	executedLead        = regexp.MustCompile(`(?i)^(?:i |we |reviewer )?(?:ran|executed|tested|checked|invoked|verified)\b`)
	commandResult       = regexp.MustCompile(`(?i)\b(pass(?:ed|es)?|ok|fail(?:ed|ure|ures)?|succeeded|completed successfully|successful(?:ly)?|exit(?:ed)?(?: code| status)? [0-9]+|green|no (?:errors|failures|diagnostics)|without (?:errors|failures|diagnostics))\b`)
	resultLabel         = regexp.MustCompile(`(?i)\b(?:pass(?:ed)?\s*(?:/|\s+or\s+)\s*fail(?:ed)?|success\s*(?:/|\s+or\s+)\s*failure|failure details|failures?\s*,\s*if any|whether (?:[\w-]+[ \t]+)*?(?:pass(?:ed|es)?|fail(?:ed|s)?))\b`)
	unquotedResult      = regexp.MustCompile(`(?:^.*?\s+[—–→]\s+)?(` + resultLabel.String() + `|` + commandResult.String() + `)`)
	quotedCommand       = regexp.MustCompile("`([^`]+)`")
	quotedCommandArg    = regexp.MustCompile(`'[^']*'|"(?:[^"\\]|\\.)*"|\\.`)
	commandPrefix       = regexp.MustCompile(`(?i)^(?:go|git|rg|make|mise|npm|npx|pnpm|yarn|cargo|pytest|python[0-9.]*|bun|uv|docker|curl|sh|bash|env|rtk|swift|gradle|mvn|dotnet)\b|^[^\s]+[/=-][^\s]*|^\S+\s+-`)
	proseSeparator      = regexp.MustCompile(`(?i)(?:\s+and(?:\s+(?:it|they))?|\s+with|\s+(?:it|they))$`)
	artifactReference   = regexp.MustCompile(`(?:^|[^\w/])(?:\.{1,2}/)*/?tmp/[^\s<>()]+`)
	pointerCue          = regexp.MustCompile(`(?i)\b(?:see|refer to|inspect|find|open|read|in|at|from)\b`)
	cleanWorktree       = regexp.MustCompile(`(?i)^(?:clean worktree|(?:the )?worktree (?:is |was )?clean)\b`)
	recordedTiming      = regexp.MustCompile(`(?i)^median\b[^\n]*:\s*[0-9]+(?:\.[0-9]+)?\s*(?:ns|us|µs|μs|ms|s)(?:[.!])?$`)
	descriptiveResult   = regexp.MustCompile(`(?i)\b(?:[0-9]+(?:\.[0-9]+)?(?:ns|us|[µμ]s|ms|s|m|h))+\b|\b(?:[0-9]+|no (?:[\w-]+ )?(?:errors|changes|issues)|unchanged|identical|match(?:es|ed)|applied cleanly)\b`)
	pendingWork         = `\b(?:not (?:yet )?(?:run|executed|tested|verified)|pending|will (?:need to |have to )?run|should run|(?:need|required|left|yet|plan) to run|to be (?:run|verified)|must run)\b`
	pendingCheck        = regexp.MustCompile(`(?i)` + pendingWork + `|^\s*(?:[-*]\s*)?(?:(?:please|then|still)\s+)?(?:run|rerun|repeat|verify|check|todo|pending|will|should|must|need)\b`)
	outcomeInstruction  = regexp.MustCompile(`(?i)^\s*(?:[-*]\s*)?(?:(?:please|then|still)\s+)*(?:verify|rerun|run\s+[0-9]+\s+(?:commands?|checks?|tests?))\b`)
	unrecordedOutcome   = regexp.MustCompile(`(?i)` + pendingWork + `|\b(?:` +
		`not (?:yet )?(?:recorded|available)|never (?:run|executed|tested|verified|recorded|available)|` +
		`no (?:(?:recorded|available|test|verification|command) )*(?:outcomes?|results?) (?:was |were |is |are )?(?:recorded|available|captured)|` +
		`(?:outcomes?|results?|checks?|tests?|commands?) (?:are |is |was |were |still )?(?:unrecorded|skipped)|` +
		`all (?:[a-z0-9]+ )?commands (?:should|will|must)|` +
		`(?:should|will|must|expected to) (?:pass|fail|run|succeed|complete|be (?:run|recorded|verified))|` +
		`not applicable)\b|` +
		`^\s*(?:[-*]\s*)?(?:please\s+|todo\b|(?:run|rerun|repeat) (?:the |all |go |pytest\b|\x60))|` +
		`^\s*(?:pending|skipped|unknown|n/?a|none|tbd|unrecorded|unavailable)\s*[.!]?$`)
	outcomeClauses = regexp.MustCompile(`(?i)[.!?;][ \t]+|\n+|,?[ \t]+(?:but|while|although|however)[ \t]+`)
	reviewClauses  = regexp.MustCompile(`(?i)([.!?;])[ \t]+((?:please |then |still )?(?:run|rerun|repeat|verify|check|todo|pending|will|should|must|need|not yet)\b)`)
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
			if onlyArtifact(strings.TrimSpace(renderedText(node, localPathText))) {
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
	commandRecord    string
	prose            string
}

func submittedChecks(input *pyjson.Object) ([]verificationCheck, error) {
	checks, err := submittedCommandChecks(Object(input.Get("submission_evidence")))
	if err != nil {
		return nil, err
	}
	reviews, _ := input.Get("verification").([]any)
	for _, entry := range reviews {
		statement, _ := entry.(string)
		statement = redact.Credentials(statement)
		// Review records are prose and may mix completed and future checks.
		// Preserve each completed statement, including those in mixed entries.
		for line := range strings.SplitSeq(reviewClauses.ReplaceAllString(statement, "$1\n$2"), "\n") {
			line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
			if check, ok := proseCheck(line); ok {
				checks = append(checks, check)
			}
		}
	}
	return checks, nil
}

// ValidateSubmissionEvidence applies the same command and outcome rules used
// to render the candidate's verification drawer.
func ValidateSubmissionEvidence(evidence *pyjson.Object) error {
	_, err := submittedCommandChecks(evidence)
	return err
}

func submittedCommandChecks(evidence *pyjson.Object) ([]verificationCheck, error) {
	var checks []verificationCheck
	if pyjson.Truthy(evidence.Get("commands")) {
		commands, ok := evidence.Get("commands").([]any)
		if !ok {
			return nil, fmt.Errorf("open_pr requires an outcome for each submitted verification command")
		}
		outcomes, _ := evidence.Get("outcomes").([]any)
		named := namedOutcomes(evidence.Get("outcomes"))
		group := false
		for i, entry := range commands {
			record := Object(entry)
			commandValue := entry
			if _, ok := entry.(*pyjson.Object); ok {
				commandValue = record.Get("command")
			}
			command := recordedCommand(commandValue)
			if command == "" {
				alternate, err := alternateCommand(record)
				if err != nil {
					return nil, err
				}
				checks = append(checks, alternate)
				group = true
				continue
			}
			outcome := recordedOutcome(record)
			if outcome == "" {
				var found bool
				outcome, found = named[command]
				if !found && len(outcomes) >= len(commands) {
					result, _ := outcomes[i].(string)
					outcome = strings.TrimSpace(result)
				}
			}
			var safeCommand string
			if argv, ok := commandValue.([]any); ok {
				safeCommand = recordedCommand(publicationArgv(argv))
			} else {
				safeCommand = redact.Credentials(command)
			}
			if onlyArtifact(safeCommand) {
				return nil, fmt.Errorf("open_pr submitted verification requires a concrete command")
			}
			outcome = redact.Credentials(outcome)
			group = group || !concreteRecordedOutcome(outcome)
			checks = append(checks, verificationCheck{command: safeCommand, outcome: outcome})
		}
		if group {
			if err := groupSubmittedChecks(checks, commands, evidence.Get("outcomes")); err != nil {
				return nil, err
			}
		}
	}
	return checks, nil
}

func recordedCommand(value any) string {
	switch value := value.(type) {
	case string:
		return strings.TrimSpace(value)
	case []any:
		args := commandArgs(value)
		if len(args) > 0 && args[0] != "" {
			return pyshlex.Join(args)
		}
	}
	return ""
}

func commandArgs(value []any) []string {
	args := make([]string, len(value))
	for i, arg := range value {
		s, ok := arg.(string)
		if !ok {
			return nil
		}
		args[i] = s
	}
	return args
}

// Mask whole argument values before shell quoting can split them into pieces.
func publicationArgv(args []any) []any {
	safe := make([]any, len(args))
	words := commandArgs(args)
	redact.CurlArgv(words)
	var previous string
	for i, arg := range args {
		value, ok := arg.(string)
		if !ok {
			safe[i] = publicationValue(arg)
			previous = ""
			continue
		}
		if words != nil {
			value = words[i]
		}
		redacted := redact.Credentials(value)
		if key, assigned, ok := strings.Cut(value, "="); ok {
			redacted = redactArgValue(key+"=", assigned, redacted)
		}
		if strings.HasPrefix(previous, "--") {
			redacted = redactArgValue(previous+" ", value, redacted)
		}
		safe[i] = redacted
		previous = value
	}
	return safe
}

func redactArgValue(prefix, value, fallback string) string {
	quoted := prefix + strconv.Quote(value)
	if safe := redact.Credentials(quoted); safe != quoted {
		if suffix, ok := strings.CutPrefix(safe, prefix); ok {
			if unquoted, err := strconv.Unquote(suffix); err == nil {
				if strings.HasSuffix(prefix, "=") {
					return prefix + unquoted
				}
				return unquoted
			}
		}
	}
	return fallback
}

// The command record supplied by the Engineer remains literal when its
// fields do not establish a canonical command/result pair.
func alternateCommand(record *pyjson.Object) (verificationCheck, error) {
	fields := pyjson.O()
	var check verificationCheck
	var candidate string
	candidates := 0
	for _, field := range record.Fields {
		switch field.Key {
		case "command", "outcome", "result", "exit", "exit_code":
			continue
		}
		fields.Set(field.Key, field.Value)
		switch field.Key {
		case "log", "log_path", "path", "artifact", "description", "name":
			continue
		}
		command := recordedCommand(field.Value)
		if command == "" || onlyArtifact(command) {
			continue
		}
		candidate = command
		candidates++
		if field.Key == "cmd" || field.Key == "argv" || field.Key == "invocation" || commandPrefix.MatchString(command) {
			check.command = redact.Credentials(command)
		}
	}
	if check.command == "" && candidates == 1 {
		check.command = redact.Credentials(candidate)
	}
	if check.command == "" {
		return check, fmt.Errorf("open_pr submitted verification requires a concrete command")
	}
	encoded, err := pyjson.EncodeEvidence(publicationValue(fields), pyjson.Unicode)
	if err != nil {
		return check, fmt.Errorf("open_pr submitted command record must be JSON serializable")
	}
	check.commandRecord = string(encoded)
	return check, nil
}

func groupSubmittedChecks(checks []verificationCheck, commands []any, outcomes any) error {
	var group strings.Builder
	group.WriteString("Commands:")
	for i := range checks {
		command := checks[i].command
		if checks[i].commandRecord != "" {
			command = checks[i].commandRecord
		}
		group.WriteString("\n" + command)
		checks[i].outcome = ""
	}
	group.WriteString("\n\nRecorded outcomes:")
	concrete := false
	for i, entry := range commands {
		record := Object(entry)
		fields := pyjson.O()
		for _, field := range record.Fields {
			switch field.Key {
			case "outcome", "result", "exit", "exit_code":
				fields.Set(field.Key, field.Value)
			}
		}
		if len(fields.Fields) == 0 {
			continue
		}
		safe := publicationValue(fields)
		encoded, err := pyjson.EncodeEvidence(safe, pyjson.Unicode)
		if err != nil {
			return fmt.Errorf("open_pr submitted outcomes must be JSON serializable")
		}
		fmt.Fprintf(&group, "\nCommand record %d: %s", i+1, encoded)
		concrete = concrete || concreteRecordedOutcome(safe)
	}
	if pyjson.Truthy(outcomes) || concreteRecordedOutcome(outcomes) {
		safe := publicationValue(outcomes)
		encoded, err := pyjson.EncodeEvidence(safe, pyjson.Unicode)
		if err != nil {
			return fmt.Errorf("open_pr submitted outcomes must be JSON serializable")
		}
		group.WriteString("\n" + string(encoded))
		concrete = concrete || concreteRecordedOutcome(safe)
	}
	if !concrete {
		return fmt.Errorf("open_pr submitted verification requires a concrete outcome for the commands")
	}
	checks[0].prose = group.String()
	return nil
}

func concreteRecordedOutcome(value any) bool {
	switch value := value.(type) {
	case string:
		if !unrecordedOutcome.MatchString(strings.TrimSpace(value)) {
			return concreteOutcome(value)
		}
		// An omitted check can share a summary with a recorded result.
		return slices.ContainsFunc(outcomeClauses.Split(value, -1), func(clause string) bool {
			return !unrecordedOutcome.MatchString(strings.TrimSpace(clause)) && !outcomeInstruction.MatchString(clause) &&
				(checkResult.MatchString(clause) || descriptiveResult.MatchString(clause)) && concreteOutcome(clause)
		})
	case bool:
		return true
	case []any:
		return slices.ContainsFunc(value, concreteRecordedOutcome)
	case *pyjson.Object:
		if value != nil {
			for _, field := range value.Fields {
				switch field.Key {
				case "command", "cmd", "argv", "invocation", "log", "log_path", "path", "artifact":
					continue
				}
				if concreteRecordedOutcome(field.Value) {
					return true
				}
			}
		}
		return false
	default:
		_, err := strconv.ParseFloat(pyjson.Str(value), 64)
		return err == nil
	}
}

func namedOutcomes(value any) map[string]string {
	named := make(map[string]string)
	switch value := value.(type) {
	case *pyjson.Object:
		if value == nil {
			return named
		}
		for _, field := range value.Fields {
			named[field.Key] = recordedOutcome(field.Value)
		}
	case []any:
		for _, entry := range value {
			record, ok := entry.(*pyjson.Object)
			if !ok {
				continue
			}
			command := recordedCommand(record.Get("command"))
			outcome := recordedOutcome(record)
			if previous, exists := named[command]; exists && previous != outcome {
				// Conflicting records cannot establish a result for this command.
				outcome = ""
			}
			named[command] = outcome
		}
	}
	return named
}

func recordedOutcome(value any) string {
	switch value := value.(type) {
	case string:
		return strings.TrimSpace(value)
	case *pyjson.Object:
		for _, field := range []string{"outcome", "result"} {
			if outcome := strings.TrimSpace(Text(value, field)); outcome != "" {
				return outcome
			}
		}
		for _, field := range []string{"exit_code", "exit"} {
			if code, err := strconv.Atoi(strings.TrimSpace(pyjson.Str(value.Get(field)))); err == nil {
				return "exit " + strconv.Itoa(code)
			}
		}
	}
	return ""
}

// With a worktree-local reference, require the outcome independently of
// anything the reader is asked to retrieve from that reference.
func concreteOutcome(outcome string) bool {
	outcome = strings.TrimSpace(artifactPointer.ReplaceAllString(outcome, "$1"))
	if outcome == "" || onlyArtifact(outcome) {
		return false
	}
	if ref := artifactReference.FindStringIndex(outcome); ref != nil {
		report := resultLabel.ReplaceAllString(outcome[:ref[0]], "")
		if cue := pointerCue.FindStringIndex(report); cue != nil {
			report = report[:cue[0]]
		}
		return commandResult.MatchString(report) || cleanWorktree.MatchString(report) || recordedTiming.MatchString(outcome)
	}
	return true
}

func proseCheck(value string) (verificationCheck, bool) {
	if outcomeLead.MatchString(value) || pendingCheck.MatchString(value) {
		return verificationCheck{}, false
	}
	statement := strings.TrimSpace(executedLead.ReplaceAllString(value, ""))
	var command, outcome string
	if quoted := quotedCommand.FindStringSubmatchIndex(statement); quoted != nil {
		command = statement[quoted[2]:quoted[3]]
		outcome = strings.TrimLeft(statement[quoted[1]:], " :;—–→-")
	} else if start := unquotedOutcomeStart(statement); start >= 0 && commandPrefix.MatchString(statement) {
		command = strings.TrimRight(statement[:start], " :;—–→-")
		command = proseSeparator.ReplaceAllString(command, "")
		outcome = statement[start:]
	}
	outcome = strings.TrimSuffix(strings.TrimSpace(outcome), ".")
	check := verificationCheck{command: command, outcome: outcome, prose: value}
	return check, command != "" && !onlyArtifact(command) && commandResult.MatchString(outcome) && concreteOutcome(outcome)
}

func unquotedOutcomeStart(statement string) int {
	status := unquotedResult.FindStringSubmatchIndex(statement)
	if status == nil {
		return -1
	}
	start := status[2]
	// A label after the separator can introduce a log note for an earlier result.
	// Hide quoted arguments while keeping byte offsets into the original statement.
	prefix := quotedCommandArg.ReplaceAllStringFunc(statement[:start], func(arg string) string {
		return strings.Repeat(" ", len(arg))
	})
	if earlier := unquotedResult.FindStringSubmatchIndex(prefix); earlier != nil && resultLabel.MatchString(statement[start:status[3]]) {
		start = earlier[2]
	}
	return start
}

func verificationDrawer(checks []verificationCheck) string {
	var drawer strings.Builder
	drawer.WriteString("<details>\n<summary>" + verificationSummary + "</summary>\n\n")
	for _, check := range checks {
		record := check.prose
		if record == "" && check.outcome == "" {
			continue
		}
		if record == "" {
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

func verifyDrawerShape(drawer *html.Node) error {
	var summary *html.Node
	for child := range drawer.ChildNodes() {
		if child.Type != html.ElementNode && strings.TrimSpace(evidenceText(child)) == "" {
			continue
		}
		summary = child
		break
	}
	if summary == nil || summary.DataAtom != atom.Summary || evidenceText(summary) != verificationSummary {
		return fmt.Errorf("open_pr drawer requires the Verification evidence summary")
	}
	for n := range drawer.Descendants() {
		if n != summary && (n.DataAtom == atom.Details || n.DataAtom == atom.Summary) {
			return fmt.Errorf("open_pr requires a single verification drawer")
		}
		if n.Parent == drawer && n.DataAtom != atom.Pre &&
			(isSupervisorLabel(evidenceText(n)) || strings.Contains(evidenceText(n), supervisorHeading) || strings.Contains(evidenceText(n), residualHeading)) {
			return fmt.Errorf("open_pr audit sections must follow the verification drawer")
		}
	}
	return nil
}

// Distinguish explicit check records from ordinary behavioral prose. A
// sentence such as "Go tests now fail fast" does not identify an invocation.
func looseVerification(node *html.Node, checks []verificationCheck) bool {
	if hiddenHTML(node) {
		return false
	}
	value := strings.TrimSpace(evidenceText(node))
	if executedLead.MatchString(value) && checkResult.MatchString(value) ||
		!outcomeLead.MatchString(value) && node.FirstChild != nil &&
			node.FirstChild.DataAtom == atom.Code && checkResult.MatchString(value) {
		return true
	}
	for _, check := range checks {
		if outcome, ok := strings.CutPrefix(value, check.command); ok && strings.HasPrefix(outcome, " ") {
			status := strings.TrimSuffix(strings.TrimSpace(outcome), ".")
			if status != "" && commandResult.FindString(status) == status {
				return true
			}
		}
	}
	for child := range node.ChildNodes() {
		if child.Type == html.ElementNode && looseVerification(child, checks) {
			return true
		}
	}
	return false
}

// Use the same strings for the PM prompt and deterministic evidence matching.
func publicationEvidence(input *pyjson.Object) *pyjson.Object {
	copy := input.Copy()
	for _, field := range []string{"submission_evidence", "verification", "must_fix", "review_summary"} {
		if value, ok := input.Lookup(field); ok {
			copy.Set(field, publicationValue(value))
		}
	}
	evidence := Object(copy.Get("submission_evidence"))
	if outcomes, ok := evidence.Get("outcomes").(*pyjson.Object); ok && outcomes != nil {
		safe := pyjson.O()
		for _, field := range outcomes.Fields {
			command := redact.Credentials(field.Key)
			value := field.Value
			if _, exists := safe.Lookup(command); exists {
				value = nil
			}
			safe.Set(command, value)
		}
		evidence.Set("outcomes", safe)
	}
	return copy
}

func publicationValue(value any) any {
	switch v := value.(type) {
	case string:
		return redact.Credentials(v)
	case []any:
		copy := make([]any, len(v))
		for i, item := range v {
			copy[i] = publicationValue(item)
		}
		return copy
	case *pyjson.Object:
		if v != nil {
			copy := pyjson.O()
			for _, field := range v.Fields {
				var safe any
				switch value := field.Value.(type) {
				case string:
					prefix := field.Key + "="
					safe = strings.TrimPrefix(redactArgValue(prefix, value, prefix+redact.Credentials(value)), prefix)
				case []any:
					switch field.Key {
					case "command", "cmd", "argv", "invocation":
						safe = publicationArgv(value)
					case "commands":
						commands := make([]any, len(value))
						for i, entry := range value {
							if argv, ok := entry.([]any); ok {
								commands[i] = publicationArgv(argv)
							} else {
								commands[i] = publicationValue(entry)
							}
						}
						safe = commands
					default:
						safe = publicationValue(value)
					}
				default:
					safe = publicationValue(value)
				}
				// Credential fields can contain values other than text.
				probe := field.Key + "=x"
				if _, text := field.Value.(string); !text && redact.Credentials(probe) != probe {
					safe = "[REDACTED]"
				}
				copy.Fields = append(copy.Fields, pyjson.Field{Key: redact.Credentials(field.Key), Value: safe})
			}
			return copy
		}
	}
	return value
}
