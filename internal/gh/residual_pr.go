package gh

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
)

// ResidualHost is the host required by the runner's residual issue URL fence.
const ResidualHost = "github.com"

// ResidualPR identifies the open pull request and section verified before a
// residual preparation was interrupted.
type ResidualPR struct {
	Repository string `json:"repository"`
	Number     int    `json:"pr_number"`
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	BaseBranch string `json:"base_branch"`
	Section    string `json:"residual_issue_section"`
}

// Verify checks the exact open PR and brackets the remote read with local
// HEAD checks so interrupted completion cannot rely on an old observation.
func (pr ResidualPR) Verify(run func([]string) Result, head func() (string, error)) error {
	if pr.Number <= 0 || pr.Section == "" || pr.HeadSHA == "" || pr.Repository == "" ||
		pr.HeadBranch == "" || pr.BaseBranch == "" || run == nil {
		return fmt.Errorf("missing residual PR verification coordinates or GitHub reader")
	}
	verifyHead := func() error {
		actual, err := head()
		if err != nil {
			return err
		}
		if actual != pr.HeadSHA {
			return fmt.Errorf("local HEAD differs from the reviewed residual PR HEAD")
		}
		return nil
	}
	if err := verifyHead(); err != nil {
		return err
	}
	result := run([]string{"api", fmt.Sprintf("repos/%s/pulls/%d", pr.Repository, pr.Number), "--hostname", ResidualHost, "-H", "Accept: application/vnd.github.html+json"})
	if result.Code != 0 {
		return fmt.Errorf("could not read residual PR #%d from GitHub", pr.Number)
	}
	type ref struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	}
	var current struct {
		Number   int    `json:"number"`
		State    string `json:"state"`
		BodyHTML string `json:"body_html"`
		Head     ref    `json:"head"`
		Base     ref    `json:"base"`
	}
	if err := json.Unmarshal([]byte(result.Out), &current); err != nil {
		return fmt.Errorf("could not decode residual PR #%d from GitHub", pr.Number)
	}
	if current.Number != pr.Number || current.State != "open" || current.Head.SHA != pr.HeadSHA ||
		current.Head.Ref != pr.HeadBranch || current.Base.Ref != pr.BaseBranch ||
		!strings.EqualFold(current.Head.Repo.FullName, pr.Repository) || !strings.EqualFold(current.Base.Repo.FullName, pr.Repository) {
		return fmt.Errorf("residual PR #%d is no longer open at the reviewed head and repository branches", pr.Number)
	}
	if !pr.hasRenderedIssueLinks(current.BodyHTML) {
		return fmt.Errorf("residual PR #%d is missing the required review issue links", pr.Number)
	}
	return verifyHead()
}

// VerifyMarkdown previews the exact outgoing body in the repository context.
func (pr ResidualPR) VerifyMarkdown(run func([]string) Result, body string) error {
	result := run([]string{"api", "markdown", "--hostname", ResidualHost, "--method", "POST", "-H", "Accept: text/html",
		"-f", "mode=gfm", "-f", "context=" + pr.Repository, "-f", "text=" + body})
	if result.Code != 0 {
		return fmt.Errorf("could not render the outgoing PR body on GitHub")
	}
	if !pr.hasRenderedIssueLinks(result.Out) {
		return fmt.Errorf("the outgoing PR body does not render all required residual issue links")
	}
	return nil
}

func visibleLinkText(r rune) bool {
	// Format controls, standalone marks, Unicode fillers and the blank Braille
	// cell cannot provide a visible label on their own.
	return unicode.IsGraphic(r) && !unicode.IsSpace(r) && !unicode.IsMark(r) &&
		!unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) && r != '\u2800'
}

// hasRenderedIssueLinks checks GitHub's rendered anchors against the issue
// numbers in the runner-owned section. Those numbers were verified when the
// output of each issue writer was recorded.
func (pr ResidualPR) hasRenderedIssueLinks(body string) bool {
	lines := strings.Split(pr.Section, "\n")
	if len(lines) < 2 {
		return false
	}
	missing := make(map[string]bool, len(lines)-1)
	for _, line := range lines[1:] {
		label, _, hasTitle := strings.Cut(line, ": ")
		number, isBullet := strings.CutPrefix(label, "- #")
		if n, err := strconv.Atoi(number); !hasTitle || !isBullet || err != nil || n <= 0 || strconv.Itoa(n) != number {
			return false
		}
		missing["/"+strings.ToLower(pr.Repository)+"/issues/"+number] = true
	}
	// GitHub has already rendered and sanitized the HTML fragment. Decode
	// its elements so comments and escaped markup cannot count as links.
	bodyDecoder := xml.NewDecoder(strings.NewReader(body))
	bodyDecoder.Strict = false
	bodyDecoder.AutoClose = xml.HTMLAutoClose
	bodyDecoder.Entity = xml.HTMLEntity
	type element struct {
		hidden, closedDetails, visibleText bool
		link                               string
	}
	stack := []element{{}}
	for {
		token, err := bodyDecoder.Token()
		switch err {
		case io.EOF:
			return len(missing) == 0
		case nil:
		default:
			return false
		}
		top := &stack[len(stack)-1]
		switch token := token.(type) {
		case xml.StartElement:
			tag := strings.ToLower(token.Name.Local)
			child := element{
				hidden:        top.hidden || (top.closedDetails && tag != "summary"),
				closedDetails: tag == "details",
			}
			switch tag {
			case "script", "style", "template":
				child.hidden = true
			}
			for _, attr := range token.Attr {
				switch strings.ToLower(attr.Name.Local) {
				case "hidden", "inert":
					child.hidden = true
				case "open":
					child.closedDetails = false
				case "href":
					if tag == "a" && token.Name.Space == "" {
						child.link = strings.TrimPrefix(attr.Value, "https://"+ResidualHost)
					}
				}
			}
			stack = append(stack, child)
		case xml.CharData:
			top.visibleText = top.visibleText || (!top.hidden && !top.closedDetails && strings.ContainsFunc(string(token), visibleLinkText))
		case xml.EndElement:
			if top.visibleText {
				delete(missing, strings.ToLower(top.link))
				stack[len(stack)-2].visibleText = true
			}
			stack = stack[:len(stack)-1]
		}
	}
}
