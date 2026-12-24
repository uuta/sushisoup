package slicer

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/gh"
)

type issueLabel struct{ Name string }

type issue struct {
	Title, Body, State, ID string
	Labels                 []issueLabel
}

type githubClient struct {
	repo string
	call gh.Func
}

func (g githubClient) openIssue(number int, fields string) (issue, error) {
	var found issue
	response := g.call([]string{"issue", "view", strconv.Itoa(number), "--repo", g.repo, "--json", fields})
	switch {
	case response.Code != 0:
		return found, fmt.Errorf("could not read %s#%d (gh exit %d)", g.repo, number, response.Code)
	case json.Unmarshal([]byte(response.Out), &found) != nil:
		return found, fmt.Errorf("invalid issue response for %s#%d", g.repo, number)
	case found.State != "OPEN":
		return found, fmt.Errorf("%s#%d must be open", g.repo, number)
	default:
		return found, nil
	}
}

func (g githubClient) create(title, body string) (int, error) {
	// Keep model text in flag values. Only the three fixed flags are allowed
	// at this boundary, so status, attention and other labels cannot be sent.
	args := []string{"issue", "create", "--repo=" + g.repo, "--title=" + title, "--body=" + body}
	for _, arg := range args[2:] {
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "--repo", "--title", "--body":
		default:
			return 0, fmt.Errorf("unexpected GitHub issue create flag %q", key)
		}
	}
	response := g.call(args)
	if response.Code != 0 {
		return 0, fmt.Errorf("gh issue create exited %d; check GitHub before retrying", response.Code)
	}
	createdURL, err := url.Parse(strings.TrimSpace(response.Out))
	if err != nil || createdURL.Scheme != "https" || createdURL.Host == "" {
		return 0, errors.New("gh issue create returned no usable issue URL; check GitHub before retrying")
	}
	prefix, number, _ := strings.Cut(createdURL.Path, "/issues/")
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 || !strings.EqualFold(prefix, "/"+g.repo) {
		return 0, errors.New("gh issue create returned an unexpected issue URL; check GitHub before retrying")
	}
	return n, nil
}

func issueRefs(numbers []int) string {
	refs := make([]string, 0, len(numbers))
	for _, n := range numbers {
		refs = append(refs, fmt.Sprintf("#%d", n))
	}
	return strings.Join(refs, ", ")
}

func (g githubClient) publish(draft plan, order []int, parent string, source int, crossReference bool) ([]int, error) {
	ids := make([]int, len(order))
	created := make([]int, 0, len(order))
	failed := func(err error) ([]int, error) {
		if len(created) > 0 {
			err = fmt.Errorf("created %s in %s before publication stopped: %w", issueRefs(created), g.repo, err)
		}
		return created, err
	}
	for _, index := range order {
		c := draft.Slices[index]
		body := render(c, func(dep int) string { return fmt.Sprintf("#%d", ids[dep]) })
		n, err := g.create(c.Title, body)
		if err != nil {
			return failed(fmt.Errorf("slice %d: %w", index+1, err))
		}
		if slices.Contains(created, n) {
			return failed(fmt.Errorf("GitHub returned issue #%d twice; check GitHub before retrying", n))
		}
		created = append(created, n)
		ids[index] = n
		if parent != "" {
			child, err := g.openIssue(n, "state,id")
			if err != nil {
				return failed(err)
			}
			if child.ID == "" {
				return failed(fmt.Errorf("issue #%d did not return a GraphQL ID", n))
			}
			response := g.call([]string{"api", "graphql", "-f", "query=" + addSubIssue,
				"-f", "parent=" + parent, "-f", "child=" + child.ID})
			var result struct {
				Data struct {
					AddSubIssue struct{ SubIssue struct{ ID string } }
				}
				Errors []json.RawMessage
			}
			if response.Code != 0 || json.Unmarshal([]byte(response.Out), &result) != nil ||
				len(result.Errors) != 0 || result.Data.AddSubIssue.SubIssue.ID != child.ID {
				return failed(fmt.Errorf("could not link sub-issue #%d or confirm the link (gh exit %d); check GitHub before retrying", n, response.Code))
			}
		}
	}
	if crossReference {
		response := g.call([]string{"issue", "comment", strconv.Itoa(source), "--repo", g.repo,
			"--body", "Drafted implementation slices: " + issueRefs(created) + "."})
		if response.Code != 0 {
			return failed(fmt.Errorf("could not cross-reference observation #%d (gh exit %d)", source, response.Code))
		}
	}
	return created, nil
}

const addSubIssue = `mutation($parent: ID!, $child: ID!) {
  addSubIssue(input: {issueId: $parent, subIssueId: $child}) { subIssue { id } }
}`

func render(c contract, dependency func(int) string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "## Goal\n\n%s\n\n", markdownText(c.Goal))
	section := func(heading string, items []string) {
		fmt.Fprintf(&body, "## %s\n\n", heading)
		for _, item := range items {
			fmt.Fprintf(&body, "- %s\n", strings.ReplaceAll(markdownText(item), "\n", "\n  "))
		}
		body.WriteString("\n")
	}
	section("Touched paths", c.TouchedPaths)
	section("In scope", c.InScope)
	section("Out of scope", c.OutOfScope)
	section("Done when", c.DoneWhen)
	section("Not done if", c.NotDoneIf)
	section("Required verification", c.RequiredVerification)
	if len(c.BeforeMergeChecks) != 0 {
		checks := make([]string, 0, len(c.BeforeMergeChecks))
		for _, check := range c.BeforeMergeChecks {
			checks = append(checks, fmt.Sprintf("%s (owner: %s, timing: %s)", check.Check, check.Owner, check.Timing))
		}
		section("Before merge checks", checks)
	}
	dependencies := []string{}
	for _, dep := range c.DependsOn {
		dependencies = append(dependencies, dependency(dep))
	}
	if len(dependencies) == 0 {
		dependencies = append(dependencies, "None.")
	}
	body.WriteString("## Dependencies\n\n")
	for _, ref := range dependencies {
		fmt.Fprintf(&body, "- %s\n", ref)
	}
	body.WriteString("\n")
	return body.String()
}

// Model fields are text. Keep Markdown block markers inside the field and
// preserve inline command formatting. Only the renderer emits headings and links.
var markdownBlock = regexp.MustCompile(`^(?:[#>+=~-]|\x60{3,}|\*|[0-9]{1,9}[.)][ \t])`)
var markdownTicks = regexp.MustCompile("`+")
var markdownHTML = strings.NewReplacer("\\", "\\\\", "<", "\\<", ">", "\\>", "&", "\\&")

func markdownText(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		escaped := escapeMarkdownLine(line)
		if marker := markdownBlock.FindStringIndex(line); marker != nil && !strings.HasPrefix(line, ">") {
			// Put the escape at the punctuation after a numeric list marker.
			at := strings.IndexAny(line[:marker[1]], "#>+=~-*`.)")
			escaped = escaped[:at] + "\\" + escaped[at:]
		}
		lines[i] = escaped
	}
	return strings.Join(lines, "\n")
}

// Markdown backslash escapes are literal inside a code span. Escape only
// the prose between spans, and leave potential opening fences to markdownText.
func escapeMarkdownLine(line string) string {
	ticks := markdownTicks.FindAllStringIndex(line, -1)
	var out strings.Builder
	end := 0
	for i := 0; i < len(ticks); i++ {
		start, width := ticks[i][0], ticks[i][1]-ticks[i][0]
		if start == 0 && width >= 3 {
			continue
		}
		for j := i + 1; j < len(ticks); j++ {
			if ticks[j][1]-ticks[j][0] != width {
				continue
			}
			out.WriteString(markdownHTML.Replace(line[end:start]))
			end = ticks[j][1]
			out.WriteString(line[start:end])
			i = j
			break
		}
	}
	out.WriteString(markdownHTML.Replace(line[end:]))
	return out.String()
}
