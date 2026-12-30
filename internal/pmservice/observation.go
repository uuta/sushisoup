package pmservice

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

// observationLabel marks a candidate Issue for the owner. It is never
// status:ready, so the launcher does not claim it.
const observationLabel = "observation"

// fileObservation publishes the run's single Engineer observation as a new
// observation Issue, or as a comment on the open one the Engineer named. It
// never changes the run: the slot is reserved before the write, and every
// failure is only logged, so PR preparation proceeds and nothing is replayed.
func (w *worker) fileObservation(run *store.PMRun) {
	repo, issue := run.Repository, run.Issue
	reserved, err := w.db.ReserveObservation(run.RunID, run.Metadata.Generation)
	if err != nil {
		fmt.Fprintf(w.errout, "WARN: observation for %s#%d not filed: %s\n", repo, issue, class(err))
		return
	}
	if reserved == nil {
		return
	}
	if err = w.publishObservation(run, reserved.Observation); err != nil {
		fmt.Fprintf(w.errout, "WARN: observation from submission %s for %s#%d not filed; not retried: %s\n", reserved.SubmissionID, repo, issue, err)
	}
}

// publishObservation performs the single GitHub write. A comment goes only to
// an open Issue in the run repository that carries the observation label;
// any other target is refused without writing.
func (w *worker) publishObservation(run *store.PMRun, note store.Observation) error {
	repo, issue := run.Repository, run.Issue
	attribution := fmt.Sprintf("#%d", issue)
	if !run.HasWritableTaskIssue() {
		if note.ExistingIssue != nil && *note.ExistingIssue == issue {
			return fmt.Errorf("existing observation targets the task number in the work repository")
		}
		if err := basesync.ValidateExternalTaskText(run.SourceRepository, run.Repository, issue, note.Summary, note.Location, note.Concern, note.Benefit); err != nil {
			return err
		}
		enabled, err := w.workIssuesEnabled(repo)
		if err != nil || !enabled {
			return err
		}
		attribution = run.TaskName()
		repo = gh.ResidualHost + "/" + repo
	}
	points := fmt.Sprintf("- Location: %s\n- Concern: %s\n- Benefit: %s", note.Location, note.Concern, note.Benefit)
	args := []string{"issue", "create", "--repo", repo, "--title", note.Summary, "--label", observationLabel, "--body", fmt.Sprintf("%s\n\nNoticed by the sushisoup Engineer while working on %s. Not queued for sushisoup; the owner decides whether to adopt it.", points, attribution)}
	if note.ExistingIssue != nil {
		target := strconv.Itoa(*note.ExistingIssue)
		raw, err := w.gh([]string{"issue", "view", target, "--repo", repo, "--json", "state,labels"})
		if err != nil {
			return err
		}
		var view struct {
			State  string
			Labels []struct{ Name string }
		}
		if err = json.Unmarshal([]byte(raw), &view); err != nil {
			return err
		}
		if view.State != "OPEN" || !slices.ContainsFunc(view.Labels, func(l struct{ Name string }) bool { return l.Name == observationLabel }) {
			return fmt.Errorf("existing_issue #%s is not an open %s Issue", target, observationLabel)
		}
		args = []string{"issue", "comment", target, "--repo", repo, "--body", fmt.Sprintf("Noticed again by the sushisoup Engineer while working on %s: %s\n\n%s", attribution, note.Summary, points)}
	}
	_, err := w.gh(args)
	return err
}

func (w *worker) workIssuesEnabled(repo string) (bool, error) {
	raw, err := w.gh([]string{"api", "--method", "GET", "repos/" + repo, "--hostname", gh.ResidualHost, "--jq", ".has_issues"})
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(raw) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("could not verify whether issues are enabled in %s", repo)
	}
}

// gh runs one GitHub CLI call and treats a nonzero exit as an error.
func (w *worker) gh(args []string) (string, error) {
	r := w.d.GH.Run(args)
	if err := runnotify.DecodeGH(r); err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", fmt.Errorf("gh exited %d", r.Code)
	}
	return r.Out, nil
}
