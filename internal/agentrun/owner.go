package agentrun

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

func strip(s string) string { return pytext.Strip(s) }
func repr(s string) string  { return pytext.Repr(s) }
func validateModel(o options) error {
	p := o.positionals
	if len(p) == 0 {
		return fmt.Errorf("a model-settings subcommand is required")
	}
	n := len(p) - 1
	valid := false
	switch p[0] {
	case "show":
		valid = n == 0
	case "set":
		valid = n == 4
	case "reset":
		valid = n == 1
	case "catalog-add":
		valid = n >= 3
	case "catalog-remove":
		valid = n >= 2
	}
	if !valid {
		return fmt.Errorf("required model-settings arguments are missing or invalid")
	}
	if p[0] != "show" && o.values["json"] != "" {
		return fmt.Errorf("unrecognized --json")
	}
	if includes(p[0], "set", "reset") {
		if _, ok := store.RoleDefaults().Lookup(p[1]); !ok {
			return fmt.Errorf("invalid choice for role")
		}
	}
	return nil
}
func showModel(result *store.ModelSettingsSnapshot, out io.Writer) {
	fmt.Fprintln(out, "Catalog:")
	for _, model := range result.Catalog {
		fmt.Fprintf(out, "  %s/%s/%s\n", model.Engine, model.Model, model.Effort)
	}
	policy := func(p *store.ReviewModelPolicy) string {
		if p == nil {
			return "none"
		}
		return p.Engine + "/" + p.Model + "/" + p.Effort
	}
	for _, role := range result.Roles {
		fmt.Fprintf(out, "%s: default=%s override=%s effective=%s\n", role.Role, policy(&role.Default), policy(role.Override), policy(&role.Effective))
	}
}
func provision(o options, dir string, d Dependencies, errout io.Writer, fail func(error) int) int {
	checkout := ""
	_, given := o.values["config"]
	if !given {
		var e error
		checkout, e = launcher.OptionalCheckout(dir, d.Environment)
		if e != nil {
			fmt.Fprintln(errout, e)
			return 1
		}
	}
	repos, e := loadOwnerRepositories(d, checkout, o.values["config"], given)
	if e != nil {
		return fail(e)
	}
	labels := [][3]string{{"status:ready", "1f883d", "Ready for the sushisoup launcher to claim"}, {"status:in-progress", "fbca04", "Sushisoup run is active before PR opening"}, {"status:pr-open", "0969da", "Sushisoup is watching an open PR"}, {"status:ready-to-merge", "0e8a16", "Verified PR is ready to merge"}, {"status:blocked", "d93f0b", "Sushisoup run needs human/external action"}, {"attention:ci-failed", "b60205", "Current PR head has failed required CI"}, {"attention:conflict", "b60205", "Current PR conflicts with its base"}, {"attention:review", "d876e3", "Current PR has review attention"}, {"observation", "c5def5", "Engineer observation candidate; not queued for sushisoup"}, {"release-blocker", "d97706", "Residual review finding to triage before release; not queued for sushisoup"}}
	failed := []string{}
	for _, repo := range repos {
		if !repo.Enabled {
			continue
		}
		ok := true
		for _, l := range labels {
			r := d.GH.Run([]string{"label", "create", l[0], "--repo", repo.FullName, "--color", l[1], "--description", l[2], "--force"})
			if e := runnotify.DecodeGH(r); e != nil {
				return fail(e)
			}
			if r.Code != 0 {
				ok = false
				fmt.Fprintf(errout, "WARN: could not provision %s on %s: %s\n", repr(l[0]), repo.FullName, strip(r.Err))
			}
		}
		if !ok {
			failed = append(failed, repo.FullName)
		}
	}
	if len(failed) > 0 {
		fmt.Fprintln(errout, "ERROR: label provisioning incomplete: "+strings.Join(failed, ", "))
		return 2
	}
	return 0
}

func loadOwnerRepositories(d Dependencies, checkout, explicit string, given bool) ([]config.Repository, error) {
	home := ""
	if !given {
		var err error
		home, err = d.Home()
		if err != nil {
			return nil, err
		}
	}
	path, err := launcher.FindConfig(checkout, home, explicit, given)
	if err != nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassFileNotFoundError, err.Error())
	}
	repos, err := config.LoadRepositories(path, d.Environment)
	if err != nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassConfigError, err.Error())
	}
	return repos, nil
}
func markPR(db Store, o options, issue, pr int, d Dependencies, errout io.Writer, fail func(error) int) int {
	v := o.values
	current, e := db.ReadPMRun(v["run"])
	if e != nil {
		return fail(e)
	}
	if current == nil {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found"))
	}
	var expected *string
	var verify []func(gh.ResidualPR) error
	if current.PRNumber == nil {
		verdict := ""
		gate := func() error {
			tree := v["worktree"]
			if tree == "" {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "--worktree is required to verify the current Git HEAD")
			}
			info, e := os.Stat(tree)
			if e != nil || !info.IsDir() {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "--worktree is not a directory: "+pathutil.Pathlib(tree))
			}
			durable, e := db.CommandCurrentResult(v["run"])
			if e != nil {
				return e
			}
			if durable == nil || durable.State != "completed" {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "current review has no completed durable result")
			}
			head, e := checked(d, tree)
			if e != nil {
				return e
			}
			if head != durable.HeadSHA {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "current Git HEAD differs from the durable review HEAD")
			}
			var measure []store.MeasureReviewGrowth
			if durable.CandidateID != nil {
				measure = append(measure, func(first, head string, locations []string) (gittext.RepairGrowth, error) {
					return gittext.MeasureRepairGrowth(context.Background(), d.Git, d.Environment, tree, first, head, locations)
				})
			}
			applied, e := db.ApplyCurrentResult(v["run"], durable.ExecutionID, head, nil, measure...)
			if e != nil {
				return e
			}
			if !includes(applied.Status, "clean", "fix_required") || applied.NextStep != "open_pr" {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "current durable review result does not authorize PR creation")
			}
			verdict = applied.Status
			if verdict == "fix_required" {
				verify = append(verify, func(proof gh.ResidualPR) error {
					if d.GH == nil {
						return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "GitHub reader is required to verify the residual PR")
					}
					if err := proof.Verify(d.GH.Run, func() (string, error) { return checked(d, tree) }); err != nil {
						return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, err.Error())
					}
					return nil
				})
			}
			expected = &durable.ExecutionID
			return nil
		}
		if e = gate(); e != nil {
			if reviewprotocol.IsClass(e, reviewprotocol.ClassRuntimeError, reviewprotocol.ClassValueError, reviewprotocol.ClassOSError, reviewprotocol.ClassFileNotFoundError, reviewprotocol.ClassUnicodeDecodeError, reviewprotocol.ClassReviewResultError) {
				fmt.Fprintf(errout, "ERROR: refusing to record pr_open: %s\nNothing was recorded. Satisfy the pre-PR review gate (a clean review or a final review with all residual issues filed) and re-run.\n", e)
				return 2
			}
			return fail(e)
		}
		if verdict == "clean" {
			fmt.Fprintln(errout, "pre-PR gate satisfied: DB-authoritative review status 'clean'")
		}
	}
	run, e := db.CommandMarkPROpen(v["run"], pr, expected, verify...)
	if e != nil {
		return fail(e)
	}
	fmt.Fprintf(errout, "%s#%d: status=%s pr=%s\n", v["repo"], issue, run.Status, prNumberText(run.PRNumber))
	return 0
}
func classifyCI(db Store, o options, issue int, d Dependencies, errout io.Writer, usage, fail func(error) int) int {
	v := o.values
	rows, e := db.ReadCIFailures(v["run"])
	if e != nil {
		return fail(e)
	}
	var record *store.CIFailure
	for _, r := range rows {
		if r.Key == v["failure-key"] {
			record = r
			break
		}
	}
	if record == nil {
		return usage(fmt.Errorf("required-check failure %s was not found", repr(v["failure-key"])))
	}
	r, e := d.DirectGH.Run([]string{"pr", "view", fmt.Sprint(record.PRNumber), "--repo", v["repo"], "--json", "headRefOid"})
	if e != nil {
		return fail(e)
	}
	if e = runnotify.DecodeGH(r); e != nil {
		return fail(e)
	}
	runtime := func(message string) int { return usage(fmt.Errorf("could not verify current PR head: %s", message)) }
	if r.Code != 0 {
		message := r.Err
		if message == "" {
			message = "gh pr view failed"
		}
		return runtime(strip(message))
	}
	raw := r.Out
	if raw == "" {
		raw = "{}"
	}
	value, e := pyjson.DecodeWithOptions([]byte(raw), pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
	if e != nil {
		return runtime("gh pr view returned malformed JSON: " + e.Error())
	}
	document, ok := value.(*pyjson.Object)
	if !ok {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassAttributeError, "JSON value has no attribute 'get'"))
	}
	head, ok := document.Get("headRefOid").(string)
	if !ok || head == "" {
		return runtime("gh pr view returned no headRefOid")
	}
	if v["classification"] == "obsolete" {
		if head == record.HeadSHA {
			return usage(fmt.Errorf("failure is still on current head %s; obsolete is invalid", head))
		}
	} else if head != record.HeadSHA {
		return usage(fmt.Errorf("failure belongs to superseded head %s; current head is %s. Classify it obsolete instead", record.HeadSHA, head))
	}
	updated, e := db.CommandClassifyCI(v["run"], v["failure-key"], v["classification"], v["summary"], o.refs, v["user-action"])
	if e != nil {
		if reviewprotocol.IsClass(e, reviewprotocol.ClassRuntimeError, reviewprotocol.ClassValueError) {
			return usage(e)
		}
		return fail(e)
	}
	fmt.Fprintf(errout, "%s#%d: CI failure %s classification=%s head=%s\n", v["repo"], issue, updated.Key, updated.Classification, updated.HeadSHA)
	return 0
}

func prNumberText(number *int) string {
	if number == nil {
		return "None"
	}
	return fmt.Sprint(*number)
}
