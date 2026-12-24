package slicer

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

func renderBody(s sliceContract, dependencies []string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "## Goal\n\n> %s\n", strings.ReplaceAll(strings.TrimSpace(s.Goal), "\n", "\n> "))
	paths := make([]string, 0, len(s.TouchedPaths))
	for _, path := range s.TouchedPaths {
		paths = append(paths, "`"+path+"`")
	}
	if len(dependencies) == 0 {
		dependencies = []string{"None."}
	}
	sections := []struct {
		heading string
		items   []string
	}{
		{"Target Files / Packages", paths},
		{"In scope", s.InScope},
		{"Out of scope", s.OutOfScope},
		{"Done when", s.DoneWhen},
		{"Not done if", s.NotDoneIf},
		{"Hard blockers / accepted deferrals", []string{"None specified."}},
		{"Required Verification", s.RequiredVerification},
		{"Dependencies", dependencies},
	}
	if len(s.BeforeMergeChecks) > 0 {
		checks := make([]string, 0, len(s.BeforeMergeChecks))
		for _, check := range s.BeforeMergeChecks {
			checks = append(checks, fmt.Sprintf("%s (owner: %s, timing: %s)", check.Check, check.Owner, check.Timing))
		}
		sections = append(sections, struct {
			heading string
			items   []string
		}{"Before Merge Checks", checks})
	}
	for _, section := range sections {
		fmt.Fprintf(&body, "\n## %s\n\n", section.heading)
		for _, item := range section.items {
			fmt.Fprintf(&body, "- %s\n", strings.ReplaceAll(strings.TrimSpace(item), "\n", "\n  "))
		}
	}
	return body.String()
}

func printResult(out io.Writer, asJSON bool, draft plan, created []createdIssue) error {
	if asJSON {
		result := struct {
			plan
			Created []createdIssue `json:"created_issues,omitempty"`
		}{draft, created}
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}
	var report strings.Builder
	for i, s := range draft.Slices {
		if i > 0 {
			report.WriteString("\n---\n\n")
		}
		title := s.Title
		if len(created) != 0 {
			title = fmt.Sprintf("[%s](%s) %s", issueRef(created[i].Number), created[i].URL, title)
		}
		fmt.Fprintf(&report, "# %s\n\n", title)
		dependencies := make([]string, 0, len(s.dependencies))
		for _, dep := range s.dependencies {
			ref := draft.Slices[dep].Title
			if len(created) != 0 {
				ref = issueRef(created[dep].Number)
			}
			dependencies = append(dependencies, ref)
		}
		report.WriteString(renderBody(s, dependencies))
	}
	_, err := io.WriteString(out, report.String())
	return err
}
