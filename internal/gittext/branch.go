package gittext

import (
	"fmt"
	"strings"

	"github.com/uuta/sushisoup/internal/pytext"
)

// ValidateBranch shares the branch safety rules across callers with different
// Git execution and error-reporting boundaries.
func ValidateBranch(branch, what string, checkRef func(string) (bool, error), invalidBranch func(string) error) error {
	if branch == "" {
		return invalidBranch("refusing to use an empty branch name as " + what)
	}
	if strings.HasPrefix(branch, "-") {
		return invalidBranch(fmt.Sprintf("refusing to use %s as %s: a branch name beginning with '-' is read by git as an option (e.g. --upload-pack=..., which would execute a program), not as a ref.", pytext.Repr(branch), what))
	}
	if strings.HasPrefix(branch, "+") {
		return invalidBranch(fmt.Sprintf("refusing to use %s as %s: a branch name beginning with '+' becomes git's force marker in a push refspec. Base recovery only performs plain non-force pushes.", pytext.Repr(branch), what))
	}
	if strings.ContainsRune(branch, 0) {
		return invalidBranch(fmt.Sprintf("refusing to use %s as %s: it contains a NUL byte.", pytext.Repr(branch), what))
	}
	valid, e := checkRef("refs/heads/" + branch)
	if e != nil {
		return e
	}
	if !valid {
		return invalidBranch(fmt.Sprintf("refusing to use %s as %s: it is not a valid git branch name.", pytext.Repr(branch), what))
	}
	return nil
}
