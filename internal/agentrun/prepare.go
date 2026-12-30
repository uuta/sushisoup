package agentrun

import (
	"fmt"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

func snapshot(d Dependencies, tree, base, head string) (*pyjson.Object, error) {
	git := func(args ...string) (string, error) { return gittext.Text(d.Git, d.Environment, tree, args...) }
	raw, e := git("diff", "--raw", "--no-abbrev", "-z", "--find-renames", "--find-copies", "--find-copies-harder", base, head, "--")
	if e != nil {
		return nil, e
	}
	parts := strings.Split(raw, "\x00")
	files := []any{}
	for i := 0; i < len(parts) && parts[i] != ""; {
		header := strings.Fields(parts[i])
		if len(header) != 5 || i+1 >= len(parts) {
			return nil, fmt.Errorf("invalid raw diff")
		}
		path := parts[i+1]
		i += 2
		status := header[4][:1]
		if includes(status, "R", "C") {
			i++
		}
		texts := []string{}
		for _, blob := range header[2:4] {
			text := ""
			if strings.Trim(blob, "0") != "" {
				size, e := git("cat-file", "-s", blob)
				if e != nil {
					return nil, e
				}
				n, e := strconv.Atoi(strip(size))
				if e != nil || n > 65536 {
					return nil, fmt.Errorf("context exceeds bounded profile inspection")
				}
				text, e = git("cat-file", "blob", blob)
				if e != nil {
					return nil, e
				}
			}
			texts = append(texts, text)
		}
		files = append(files, pyjson.O("path", path, "status", status, "old_mode", strings.TrimLeft(header[0], ":"), "new_mode", header[1], "before", texts[0], "after", texts[1]))
	}
	added, deleted := 0, 0
	raw, e = git("diff", "--no-renames", "--numstat", "-z", base, head, "--")
	if e != nil {
		return nil, e
	}
	for _, row := range strings.Split(raw, "\x00") {
		if row == "" {
			continue
		}
		p := strings.SplitN(row, "\t", 3)
		if len(p) != 3 {
			return nil, fmt.Errorf("invalid numstat")
		}
		a, e := strconv.Atoi(p[0])
		if e != nil {
			return nil, e
		}
		b, e := strconv.Atoi(p[1])
		if e != nil {
			return nil, e
		}
		added += a
		deleted += b
	}
	diff, e := git("diff", "--no-ext-diff", "--no-textconv", "--no-color", base, head, "--")
	if e != nil {
		return nil, e
	}
	return pyjson.O("base", base, "head", head, "diff", diff, "added", added, "deleted", deleted, "files", files), nil
}
func compact(value string) *pyjson.Object {
	cut := value
	if len(cut) > 32768 {
		cut = cut[:32768]
		for !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
	}
	return pyjson.O("text", cut, "sha256", reviewprocess.Digest([]byte(value)), "bytes", len(value), "truncated", len(cut) < len(value))
}
func prepareCandidate(db Store, a store.EngineerReport, run *store.PMRun, tree string, d Dependencies) (*pyjson.Object, error) {
	planning, e := db.EngineerPlanning(a.RunID, run.Metadata.Generation, true)
	if e != nil {
		return nil, e
	}
	if planning == nil || (run.HasWritableTaskIssue() && strip(planning.Input.Contract) == "") {
		return nil, store.EngineerRejected("the Engineer assignment has no durable issue contract; candidate NOT recorded")
	}
	contract := planning.Input.Contract
	if !run.HasWritableTaskIssue() {
		if planning.Input.Title == "" {
			return nil, store.EngineerRejected("the Engineer assignment has no approved task title; candidate NOT recorded")
		}
		contract = run.TaskName() + "\n" + pmprotocol.ExternalTaskPolicy + "\n\n" + planning.Input.Title + "\n\n" + contract
	}
	spec, _ := reviewprotocol.Specification(reviewprotocol.Standard)
	floor := spec.Get("floor").([]any)
	dropped := pyjson.O()
	for _, name := range obj(spec.Get("lenses")).Keys() {
		found := false
		for _, v := range floor {
			if v == name {
				found = true
			}
		}
		if !found {
			dropped.Set(name, "not selected by the finite default review profile")
		}
	}
	evidence, e := pyjson.DecodeWithOptions(a.Evidence, pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
	if e != nil {
		return nil, e
	}
	verification, e := pyjson.EncodeEvidence(evidence, pyjson.Canonical)
	if e != nil {
		return nil, e
	}
	request := pyjson.O("contract", contract, "verification", string(verification), "lenses", floor, "optional_lenses", pyjson.O(), "dropped_lenses", dropped)
	run, e = db.ReadPMRun(a.RunID)
	if e != nil {
		return nil, e
	}
	if filepath.Base(tree) != run.WorktreeBasename {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "worktree does not match run")
	}
	head, e := checked(d, tree)
	if e != nil {
		return nil, e
	}
	id := a.IDs[3]
	directory, e := reviewprocess.ExecutionArtifactDir(tree, id, "tmp/review-executions/"+id)
	if e != nil {
		return nil, e
	}
	if e = os.MkdirAll(filepath.Dir(directory), 0777); e != nil {
		return nil, e
	}
	if e = os.Mkdir(directory, 0700); e != nil {
		info, statErr := os.Stat(directory)
		if !os.IsExist(e) || statErr != nil || !info.IsDir() {
			return nil, e
		}
	}
	var previous *store.ReviewExecution
	rewrite := run.Rewrite
	if rewrite == nil || rewrite.StepID != a.Step || rewrite.RestoreSHA != a.Base {
		previous, e = db.ReviewLatestCompleted(a.RunID, id)
		if e != nil {
			return nil, e
		}
	}
	git := func(args ...string) (string, error) { return gittext.Text(d.Git, d.Environment, tree, args...) }
	target, e := git("merge-base", "HEAD", "origin/"+run.ParentBranch)
	if e != nil {
		return nil, e
	}
	target = strip(target)
	base := a.Base
	if _, e = git("merge-base", "--is-ancestor", base, head); e != nil {
		return nil, e
	}
	reviewBase, mode := base, "initial"
	priorFindings, priorVerification, history := []any{}, []any{}, []any{}
	if previous != nil && previous.State == "completed" {
		priorHead := previous.HeadSHA
		if _, e = git("merge-base", "--is-ancestor", priorHead, head); e != nil {
			return nil, e
		}
		priorDir, e := reviewprocess.ExecutionArtifactDir(tree, previous.ExecutionID, previous.ArtifactRelativePath)
		if e != nil {
			return nil, e
		}
		load := func(name, digest string) (any, error) {
			raw, e := os.ReadFile(filepath.Join(priorDir, name))
			if e != nil {
				return nil, e
			}
			if reviewprocess.Digest(raw) != digest {
				what := "request"
				if name == "result.json" {
					what = "result"
				}
				return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "completed predecessor "+what+" hash does not match execution")
			}
			return pyjson.Decode(raw)
		}
		value, e := load("result.json", stringValue(previous.ResultSHA256))
		if e != nil {
			return nil, e
		}
		priorResult, e := reviewprotocol.ValidateReviewResult(value, filepath.Join(priorDir, "result.json"), false)
		if e != nil {
			return nil, e
		}
		priorFindings = priorResult.Get("must_fix").([]any)
		value, e = load("request.json", previous.RequestSHA256)
		if e != nil {
			return nil, e
		}
		priorRequest, e := reviewprotocol.ValidateRequest(value)
		if e != nil {
			return nil, e
		}
		if priorRequest.Get("head_sha") != priorHead {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "completed predecessor request HEAD does not match execution")
		}
		priorVerification = append(priorVerification, pyjson.O("execution_id", previous.ExecutionID, "head_sha", priorHead, "request_sha256", previous.RequestSHA256, "verification", priorRequest.Get("verification"), "review_verification", priorResult.Get("verification")))
		if older, ok := priorRequest.Get("prior_verification_evidence").([]any); ok {
			priorVerification = append(priorVerification, older[:min(4, len(older))]...)
		}
		reviewBase = priorHead
		if priorHead == head && rewrite == nil {
			value, exists := priorRequest.Lookup("reviewed_from_sha")
			if !exists {
				value = priorRequest.Get("base_sha")
			}
			var ok bool
			reviewBase, ok = value.(string)
			if !ok || len(reviewBase) != 40 || strings.Trim(reviewBase, "0123456789abcdef") != "" {
				return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "completed predecessor has no valid reviewed-from SHA")
			}
			if _, e = git("merge-base", "--is-ancestor", reviewBase, head); e != nil {
				return nil, e
			}
		}
		mode = "follow_up"
	}
	diff, e := git("diff", "--no-ext-diff", "--no-textconv", reviewBase, head, "--")
	if e != nil {
		return nil, e
	}
	request.Set("diff", diff)
	if len(diff) > 256*1024 {
		relative := "tmp/review-executions/" + id + "/full.diff"
		if e = reviewprocess.WriteImmutable(filepath.Join(directory, "full.diff"), []byte(diff), "full review diff"); e != nil {
			return nil, e
		}
		stat, e := git("diff", "--stat", reviewBase, head, "--")
		if e != nil {
			return nil, e
		}
		names, e := git("diff", "--name-status", reviewBase, head, "--")
		if e != nil {
			return nil, e
		}
		request.Set("diff", pyjson.O("kind", "review-diff-artifact/v1", "base_sha", reviewBase, "head_sha", head, "artifact_relative_path", relative, "sha256", reviewprocess.Digest([]byte(diff)), "bytes", len(diff), "stat", compact(stat), "name_status", compact(names)))
	}
	paths := func(base string) ([]any, error) {
		text, e := git("diff", "--name-only", "-z", base, head, "--")
		values := []any{}
		for _, p := range strings.Split(text, "\x00") {
			if p != "" {
				values = append(values, p)
			}
		}
		return values, e
	}
	branchPaths, e := paths(target)
	if e != nil {
		return nil, e
	}
	direct, e := paths(reviewBase)
	if e != nil {
		return nil, e
	}
	if mode == "follow_up" {
		raw, e := db.ReviewDispositionHistory(a.RunID, id)
		if e != nil {
			return nil, e
		}
		value, e := pyjson.Decode(raw)
		if e != nil {
			return nil, e
		}
		history = value.([]any)
	}
	for _, f := range pyjson.O("base_sha", base, "target_base_sha", target, "parent_branch", run.ParentBranch, "branch_changed_paths", branchPaths, "head_sha", head, "review_mode", mode, "reviewed_from_sha", reviewBase, "directly_affected_paths", direct, "prior_accepted_findings", priorFindings, "prior_verification_evidence", priorVerification, "prior_review_dispositions", history).Fields {
		request.Set(f.Key, f.Value)
	}
	snapshots := []*pyjson.Object{}
	for _, b := range []string{target, reviewBase} {
		s, e := snapshot(d, tree, b, head)
		if e != nil {
			snapshots = nil
			break
		}
		snapshots = append(snapshots, s)
	}
	sticky, e := db.ReviewLineageStandard(a.RunID)
	if e != nil {
		return nil, e
	}
	assessment := reviewprotocol.Classify(snapshots, sticky || rewrite != nil, !reviewprotocol.HasCommandEvidence(evidence), false)
	request.Set("profile_assessment", assessment)
	light := assessment.Get("profile") == reviewprotocol.Lightweight
	if light {
		all := []any{}
		for _, s := range snapshots {
			all = append(all, s)
		}
		request.Set("profile_context", pyjson.O("contract", contract, "verification", string(verification), "snapshots", all))
	}
	path := filepath.Join(directory, "candidate.json")
	var raw []byte
	err := db.LockPMRun(a.RunID, func(tx AnchorTx, current *store.PMRun) error {
		generation := run.Metadata.Generation
		meta := current.Metadata
		if meta.Generation != generation || includes(current.Status, "done", "cancelled") {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "candidate preparation generation/status changed")
		}
		anchor := meta.PreparedInputs[id]
		anchored := anchor != nil
		var rawOptions []byte
		if anchored {
			if anchor.Generation != generation || anchor.HeadSHA != head {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "prepared candidate identity changed")
			}
			rawOptions = anchor.ProfileOptions
		} else {
			if _, e := os.Lstat(path); e == nil {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "prepared candidate has no trusted policy snapshot")
			}
			var e error
			rawOptions, e = tx.ReviewOptions()
			if e != nil {
				return e
			}
		}
		value, e := pyjson.Decode(rawOptions)
		if e != nil {
			return e
		}
		options := obj(value)
		if !anchored && !light {
			options.Delete(reviewprotocol.Lightweight)
		}
		expected := 1
		if light {
			expected = 2
		}
		if len(options.Fields) != expected || options.Get(reviewprotocol.Standard) == nil || light && options.Get(reviewprotocol.Lightweight) == nil {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "prepared candidate has invalid profile options")
		}
		for _, f := range options.Fields {
			value, e := reviewprotocol.ValidateSpecification(f.Value)
			if e != nil {
				return e
			}
			if value.Get("profile") != f.Key {
				return reviewprotocol.NewError(reviewprotocol.ClassValueError, "prepared candidate profile identity mismatch")
			}
		}
		request.Set("profile_options", options)
		if _, e := reviewprotocol.ValidateRequest(request); e != nil {
			return e
		}
		raw, e = pyjson.Encode(request, pyjson.Canonical)
		if e != nil {
			return e
		}
		digest := reviewprocess.Digest(raw)
		if anchored {
			if digest != anchor.InputSHA256 {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "prepared candidate context changed")
			}
		} else {
			rawOptions, e = pyjson.Encode(options, pyjson.Unicode)
			if e != nil {
				return e
			}
			return tx.AnchorPrepared(current.RunID, id, store.PreparedReviewInput{Generation: generation, HeadSHA: head, InputSHA256: digest, ProfileOptions: rawOptions})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if e = reviewprocess.WriteImmutable(path, raw, "review request"); e != nil {
		return nil, e
	}
	return request, nil
}
