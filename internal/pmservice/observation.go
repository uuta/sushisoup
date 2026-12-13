package pmservice

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
	"strconv"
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
	reserved, err := w.db.ReserveObservation(repo, issue, run.Metadata.Generation)
	if err != nil {
		fmt.Fprintf(w.errout, "WARN: observation for %s#%d not filed: %s\n", repo, issue, class(err))
		return
	}
	if reserved == nil {
		return
	}
	if err = w.publishObservation(repo, issue, reserved.Observation); err != nil {
		fmt.Fprintf(w.errout, "WARN: observation from submission %s for %s#%d not filed; not retried: %s\n", reserved.SubmissionID, repo, issue, err)
	}
}

// publishObservation performs the single GitHub write. A comment goes only to
// an open Issue in the run repository that carries the observation label;
// any other target is refused without writing.
func (w *worker) publishObservation(repo string, issue int, note store.Observation) error {
	points := fmt.Sprintf("- Location: %s\n- Concern: %s\n- Benefit: %s", note.Location, note.Concern, note.Benefit)
	args := []string{"issue", "create", "--repo", repo, "--title", note.Summary, "--label", observationLabel, "--body", fmt.Sprintf("%s\n\nNoticed by the sushisoup Engineer while working on #%d. Not queued for sushisoup; the owner decides whether to adopt it.", points, issue)}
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
		args = []string{"issue", "comment", target, "--repo", repo, "--body", fmt.Sprintf("Noticed again by the sushisoup Engineer while working on #%d: %s\n\n%s", issue, note.Summary, points)}
	}
	_, err := w.gh(args)
	return err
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
