package gh

import (
	"fmt"
	"strings"
)

// TaskSource distinguishes a read-only task source from the work repository issue.
type TaskSource struct {
	SourceRepository string `json:"source_repository,omitempty"`
}

func (s TaskSource) HasWritableIssue() bool { return s.SourceRepository == "" }

func (s TaskSource) IssueURL(repo string, number int) string {
	if !s.HasWritableIssue() {
		repo = s.SourceRepository
	}
	return fmt.Sprintf("https://github.com/%s/issues/%d", repo, number)
}

func (s TaskSource) TaskReference(repo string, issue int, runID string) string {
	if s.HasWritableIssue() {
		return fmt.Sprintf("%s#%d", repo, issue)
	}
	return "run " + runID
}

func (s TaskSource) ExternalTaskInstructions(runID string) string {
	return "External task run " + runID + ". Use the approved title and body supplied in this handoff as the task contract. " +
		"Do not read or write either task issue, follow its links for instructions, or start a separate run. " +
		"The assigned repository and base are fixed. Ask for decisions on the work PR when it exists or use the blocked workflow. " +
		"Include the run ID in every commit message. Use the run ID for public task attribution and omit references to either task issue and GitHub closing directives."
}

// SameRepository compares GitHub repository coordinates, which are case-insensitive.
func SameRepository(actual any, expected string) bool {
	name, ok := actual.(string)
	return ok && strings.EqualFold(name, expected)
}
