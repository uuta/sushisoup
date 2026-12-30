package agentrun

import (
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func validateResume(o *options) error {
	if len(o.positionals) != 1 {
		return fmt.Errorf("expected <owner/repo>#<issue> [--reset-fix-rounds] [--reason <text>]")
	}
	repo, issue, ok := strings.Cut(o.positionals[0], "#")
	if !ok || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`).MatchString(repo) {
		return fmt.Errorf("expected <owner/repo>#<issue>")
	}
	n, err := launcher.ParseIssueNumber(issue)
	if err != nil || n <= 0 {
		return fmt.Errorf("issue must be a positive integer")
	}
	if reason, present := o.values["reason"]; present && strip(reason) == "" {
		return fmt.Errorf("--reason must be non-empty when provided")
	}
	o.values["repo"], o.values["issue"] = repo, issue
	return nil
}

func resume(db Store, o options, issue int, d Dependencies, out, errout io.Writer, fail func(error) int) int {
	actor := d.GH.Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"})
	login := strings.TrimSpace(actor.Out)
	if actor.Code != 0 || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*(\[bot\])?$`).MatchString(login) {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "could not identify the authenticated GitHub user; nothing was resumed"))
	}
	reason := o.values["reason"]
	if reason == "" {
		reason = "Owner requested resumption after investigating the stop."
	}
	repo := o.values["repo"]
	run, err := db.ReadPMRun(repo, issue)
	if err != nil {
		return fail(err)
	}
	if err = resumeEligibility(d.GH, repo, issue, run); err != nil {
		return fail(err)
	}
	event, err := db.CommandResume(repo, issue, o.values["reset-fix-rounds"] != "", login, reason)
	if err != nil {
		return fail(err)
	}
	// Use the committed event so the Issue comment and DB audit agree, including time.
	raw := event.Audit
	body := fmt.Sprintf("Agent run resumed: %s → %s.\n\nResume audit (quoted JSON data):\n\n```json\n%s\n```", event.PreviousStatus, event.Status, raw)
	result := d.GH.Run([]string{"issue", "comment", fmt.Sprint(issue), "--repo", gh.ResidualHost+"/"+repo, "--body", body})
	if result.Code != 0 {
		fmt.Fprintf(errout, "%s#%d: resumed and audit saved, but Issue comment failed. Inspect the Issue before posting the audit manually; do not repeat resume.\nAudit: %s\n", repo, issue, raw)
		return 1
	}
	fmt.Fprintf(out, "%s#%d: status=%s; resumed by %s at %s; audit saved and Issue comment posted\n", repo, issue, event.Status, login, event.ResumedAt)
	return 0
}

// Failed or malformed external reads grant no permission to change the run.
func resumeEligibility(github GitHub, repo string, issue int, run *store.PMRun) error {
	status := ""
	if run != nil {
		status = run.Status
	}
	switch status {
	case "cancelled":
		if run.PRNumber != nil {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "cancelled run already has a PR; create a new Issue; nothing was resumed")
		}
	case "blocked":
	default:
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "resume requires a blocked or cancelled run; nothing was resumed")
	}
	result := github.Run([]string{"issue", "view", fmt.Sprint(issue), "--repo", gh.ResidualHost+"/"+repo, "--json", "state"})
	value, err := pyjson.Decode([]byte(result.Out))
	if result.Code != 0 || err != nil || (obj(value).Get("state") != "OPEN" && obj(value).Get("state") != "CLOSED") {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "could not verify Issue state; nothing was resumed")
	}
	if obj(value).Get("state") == "CLOSED" {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "Issue is closed; reopen it before running sushisoup resume; nothing was resumed")
	}
	return nil
}
