package gh

import (
	"encoding/json"
	"fmt"
	"strings"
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
	result := run([]string{"api", fmt.Sprintf("repos/%s/pulls/%d", pr.Repository, pr.Number)})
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
		Number int    `json:"number"`
		State  string `json:"state"`
		Body   string `json:"body"`
		Head   ref    `json:"head"`
		Base   ref    `json:"base"`
	}
	if err := json.Unmarshal([]byte(result.Out), &current); err != nil {
		return fmt.Errorf("could not decode residual PR #%d from GitHub", pr.Number)
	}
	if current.Number != pr.Number || current.State != "open" || current.Head.SHA != pr.HeadSHA ||
		current.Head.Ref != pr.HeadBranch || current.Base.Ref != pr.BaseBranch ||
		current.Head.Repo.FullName != pr.Repository || current.Base.Repo.FullName != pr.Repository {
		return fmt.Errorf("residual PR #%d is no longer open at the reviewed head and repository branches", pr.Number)
	}
	if !strings.Contains(current.Body, pr.Section) {
		return fmt.Errorf("residual PR #%d is missing the required review issue links", pr.Number)
	}
	return verifyHead()
}
