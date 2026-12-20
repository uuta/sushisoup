package gh

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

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
	result := run([]string{"api", fmt.Sprintf("repos/%s/pulls/%d", pr.Repository, pr.Number), "-H", "Accept: application/vnd.github.html+json"})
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
		current.Head.Repo.FullName != pr.Repository || current.Base.Repo.FullName != pr.Repository {
		return fmt.Errorf("residual PR #%d is no longer open at the reviewed head and repository branches", pr.Number)
	}
	if !pr.hasRenderedIssueLinks(current.BodyHTML) {
		return fmt.Errorf("residual PR #%d is missing the required review issue links", pr.Number)
	}
	return verifyHead()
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
		missing["/"+pr.Repository+"/issues/"+number] = true
	}
	page, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return false
	}
	var walk func(*html.Node) bool
	walk = func(n *html.Node) bool {
		switch n.DataAtom {
		case atom.Script, atom.Style, atom.Template:
			return false
		}
		var href string
		detailsClosed := n.DataAtom == atom.Details
		for _, attr := range n.Attr {
			switch attr.Key {
			case "hidden", "inert":
				return false
			case "open":
				detailsClosed = false
			case "href":
				href = attr.Val
			}
		}
		visibleText := n.Type == html.TextNode && strings.TrimSpace(n.Data) != ""
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			if !detailsClosed || child.DataAtom == atom.Summary {
				visibleText = walk(child) || visibleText
			}
		}
		if n.DataAtom == atom.A && n.Namespace == "" && visibleText {
			delete(missing, strings.TrimPrefix(href, "https://github.com"))
		}
		return visibleText
	}
	walk(page)
	return len(missing) == 0
}
