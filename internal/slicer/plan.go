package slicer

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/uuta/sushisoup/internal/pyjson"
)

type plan struct {
	Slices []contract `json:"slices"`
}

type contract struct {
	Title                string       `json:"title"`
	Goal                 string       `json:"goal"`
	TouchedPaths         []string     `json:"touched_paths"`
	InScope              []string     `json:"in_scope"`
	OutOfScope           []string     `json:"out_of_scope"`
	DoneWhen             []string     `json:"done_when"`
	NotDoneIf            []string     `json:"not_done_if"`
	RequiredVerification []string     `json:"required_verification"`
	BeforeMergeChecks    []mergeCheck `json:"before_merge_checks,omitempty"`
	DependsOn            []int        `json:"depends_on"`
}

type mergeCheck struct {
	Check  string `json:"check"`
	Owner  string `json:"owner"`
	Timing string `json:"timing"`
}

var scopedTitle = regexp.MustCompile(`^\[[^\[\]\s][^\[\]\r\n]*\] \S[^\r\n]*$`)
var drivePath = regexp.MustCompile(`^[A-Za-z]:`)
var localCommand = regexp.MustCompile("^\x60[^\x60\\r\\n]+\x60(?:[ .:—-].*)?$")
var hostedCheck = regexp.MustCompile(`(?i)\b(?:github actions|github checks?|hosted (?:ci|workflow|pipeline)|ci-only|statuscheckrollup|check-runs|check-suites|workflow runs?|pipeline runs?|ci (?:job|run|workflow|check|status|pipeline|result|dashboard)|checks tab|gh\s+(?:run|workflow|api|pr|issue|release)\b|https?://[^\s]+/(?:actions|checks)(?:/|\b)|(?:ci|pipeline|workflow|checks)\s+(?:is |are )?(?:green|passing|passes|succeeds|success(?:ful)?)\b)`)
var tmpEvidence = regexp.MustCompile(`(?i)(?:^|[^\w.-])(?:\./)?tmp/`)
var observation = regexp.MustCompile(`(?i)\b(?:expect(?:ed|s)?|shows?|returns?|contains?|reports?|renders?|prints?|exits?|matches?|displays?|outputs?|appears?|fails?|passes?|remains?|changes?|equals?|includes?|rejects?)\b`)
var vagueTarget = regexp.MustCompile(`(?i)^(?:verify|confirm|check|test|ensure|run|inspect)\s+(?:that\s+)?(?:everything|it|the changes?|the feature|the implementation|tests?|all tests|correctness)\s*(?:works?|passes?|correctly|as expected)?[.!]?$`)
var proseCheck = regexp.MustCompile(`(?i)^(?:verify|confirm|ensure|inspect|check|open|review|test|run|look)\b`)
var researchText = regexp.MustCompile(`(?i)\b(?:as (?:reading material|reference|background)|for (?:reference|review|inspection)|(?:reading|inspection|review|assessment) of|whether (?:to|we|the)|(?:findings|recommendations) (?:from|are|in)|existing (?:behavior|policy) only)\b`)
var externalPlace = regexp.MustCompile(`(?i)\b(?:issue (?:comments?|body|description|thread)|(?:github|issue|pr|pull request) comments?|slack|meeting|discussion)\b`)
var repositoryActor = regexp.MustCompile(`(?i)\b(?:CLI|parser|handler|renderer|command|function|component|local tests?|adapter|service|script|source|config|code)\b`)
var policyWork = regexp.MustCompile(`(?i)\b(?:investigat\w*|clarif\w*|decid\w*|decision|recommend\w*|audit|research\w*|discuss\w*|determin\w*|proposal|policy|specification|assess\w*)\b`)
var readOnlyWork = regexp.MustCompile(`(?i)^(?:only\s+)?(?:read|inspect|review|study|audit|investigate|research|analy[sz]e|discuss|decide|recommend|determine|clarify|assess|survey|collect|summarize)\b`)
var noRepoChange = regexp.MustCompile(`(?i)\b(?:no (?:code|source|repo(?:sitory)?|file|worktree) (?:changes?|edits?|diff)|without (?:any )?(?:code|source|repo(?:sitory)?|file) (?:changes?|edits?)|(?:checkout|worktree|repository|code|source) (?:stays?|remains?) unchanged)\b`)
var externalDeliverable = regexp.MustCompile(`(?i)^(?:post|record|share|report|publish|write|leave|document|capture|agree|decide|summarize|deliver|add|put|comment|update)\b.*\b(?:issue (?:comment|body|description|thread)|comment on (?:the |an? )?issue|(?:github|issue|pr|pull request) comment|slack|meeting|discussion)\b`)
var checkoutDiff = regexp.MustCompile(`(?i)\b(?:git diff|repo(?:sitory)? (?:diff|change)|(?:reviewable|committed|tracked) (?:diff|change|edit|file))\b`)

func nonblank(text string) bool { return strings.TrimSpace(text) != "" }

func validPath(name string) bool {
	return name != "." && path.Clean(name) == name && !strings.HasPrefix(name, "/") &&
		!drivePath.MatchString(name) && !strings.ContainsAny(name, "\\") && strings.TrimSpace(name) == name &&
		strings.IndexFunc(name, unicode.IsControl) < 0 && !slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
		return part == ".." || strings.EqualFold(part, ".git")
	})
}

func validVerification(text string) bool {
	text = strings.TrimSpace(text)
	if hostedCheck.MatchString(text) || tmpEvidence.MatchString(text) || vagueTarget.MatchString(text) {
		return false
	}
	if localCommand.MatchString(text) {
		command := strings.Split(text, "`")[1]
		return concreteCommand(command)
	}
	if concreteCommand(text) {
		return true
	}
	// A manual check must give the reader a local target and an expected observation.
	return observation.MatchString(text) && (strings.Contains(text, "`") ||
		strings.Contains(text, "/") || strings.Contains(strings.ToLower(text), "localhost")) &&
		!strings.Contains(strings.ToLower(text), "https://")
}

func concreteCommand(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 || proseCheck.MatchString(text) || !commandName.MatchString(fields[0]) {
		return false
	}
	if len(fields) == 1 {
		return strings.HasPrefix(fields[0], "./") || commandAction.MatchString(fields[0]) || standaloneCheck.MatchString(fields[0])
	}
	// A bare executable plus arbitrary prose does not identify an invocation.
	return slices.ContainsFunc(fields[1:], func(arg string) bool {
		return strings.HasPrefix(arg, "-") || strings.ContainsAny(arg, "/.=\\") || commandAction.MatchString(arg)
	})
}

var commandName = regexp.MustCompile(`^(?:\./)?[\w][\w./+-]*$`)
var standaloneCheck = regexp.MustCompile(`^(?:make|pytest|rspec|rubocop|ruff|golangci-lint|shellcheck|eslint|prettier)$`)
var commandAction = regexp.MustCompile(`^(?:test[s]?|build|lint|check|typecheck|vet|run|exec|diff|status|verify|format|fmt|validate|check-format|test-[\w-]+|[\w.-]+:[\w.-]+)$`)

func implementation(c contract) bool {
	outcomes := append([]string{c.Goal}, c.DoneWhen...)
	for _, outcome := range outcomes {
		if noRepoChange.MatchString(outcome) {
			return false
		}
	}
	// External publishing is a legitimate behavior of code. Look for an
	// affirmative change to a repository target, independently of its verb.
	change := func(text string) bool {
		text = strings.TrimSpace(text)
		if readOnlyWork.MatchString(text) || researchText.MatchString(text) || externalDeliverable.MatchString(text) && !repositoryActor.MatchString(text) {
			return false
		}
		return checkoutDiff.MatchString(text) || slices.ContainsFunc(c.TouchedPaths, func(name string) bool {
			return strings.Contains(text, name)
		})
	}
	if slices.ContainsFunc(append(outcomes, c.InScope...), change) {
		return true
	}
	// Most contracts describe normal implementation behavior without repeating
	// the path list. Require affirmative repository evidence when all stated
	// outcomes describe investigation or external deliverables.
	if readOnlyWork.MatchString(c.Goal) || readOnlyWork.MatchString(strings.TrimSpace(strings.SplitN(c.Title, "]", 2)[1])) {
		return false
	}
	return slices.ContainsFunc(c.DoneWhen, func(text string) bool {
		if readOnlyWork.MatchString(text) || researchText.MatchString(text) {
			return false
		}
		if externalPlace.MatchString(text) || policyWork.MatchString(text) {
			return repositoryActor.MatchString(text) && observation.MatchString(text)
		}
		return true
	})
}

func validate(value any, limit int, checkout *os.Root) (plan, []int, error) {
	var draft plan
	raw, err := pyjson.Encode(value, pyjson.CompactASCII)
	if err != nil {
		return draft, nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&draft); err != nil {
		return draft, nil, fmt.Errorf("invalid slice schema: %w", err)
	}
	if len(draft.Slices) < 1 || len(draft.Slices) > limit || len(draft.Slices) > 5 {
		return draft, nil, fmt.Errorf("expected 1–%d slices", limit)
	}
	objects, ok := value.(*pyjson.Object)
	list, listOK := objects.Get("slices").([]any)
	if !ok || !listOK || len(objects.Fields) != 1 {
		return draft, nil, fmt.Errorf("expected an object with a slices array")
	}
	for i, c := range draft.Slices {
		object, _ := list[i].(*pyjson.Object)
		if err := validateContract(c, object); err != nil {
			return draft, nil, fmt.Errorf("slice %d: %w", i+1, err)
		}
	}
	order, err := dependencyOrder(draft.Slices, checkout)
	return draft, order, err
}

func validateContract(c contract, object *pyjson.Object) error {
	if _, ok := object.Get("title").(string); !ok {
		return fmt.Errorf("expected a slice object with title and goal")
	}
	if _, ok := object.Get("goal").(string); !ok {
		return fmt.Errorf("expected a slice object with title and goal")
	}
	if !scopedTitle.MatchString(c.Title) || !nonblank(c.Goal) {
		return fmt.Errorf("expected a [scope] title and a non-empty goal")
	}
	lists := []struct {
		name  string
		items []string
	}{
		{"touched_paths", c.TouchedPaths}, {"in_scope", c.InScope}, {"out_of_scope", c.OutOfScope},
		{"done_when", c.DoneWhen}, {"not_done_if", c.NotDoneIf}, {"required_verification", c.RequiredVerification},
	}
	for _, list := range lists {
		if _, ok := object.Get(list.name).([]any); !ok || len(list.items) == 0 || slices.ContainsFunc(list.items, func(text string) bool { return !nonblank(text) }) {
			return fmt.Errorf("%s must contain non-empty strings", list.name)
		}
	}
	if slices.ContainsFunc(c.TouchedPaths, func(name string) bool { return !validPath(name) }) {
		return fmt.Errorf("touched_paths must be clean repository-relative paths outside .git")
	}
	if slices.ContainsFunc(c.RequiredVerification, func(text string) bool { return !validVerification(text) }) {
		return fmt.Errorf("required_verification must identify concrete local commands or observable worktree checks")
	}
	if !implementation(c) {
		return fmt.Errorf("contract must deliver a reviewable repository change")
	}
	if checks, exists := object.Lookup("before_merge_checks"); exists {
		raw, ok := checks.([]any)
		if !ok {
			return fmt.Errorf("before_merge_checks must be an array")
		}
		for _, value := range raw {
			check, ok := value.(*pyjson.Object)
			if !ok || !exactKeys(check, "check", "owner", "timing") {
				return fmt.Errorf("before_merge_checks require a check, owner and timing")
			}
		}
	}
	for _, check := range c.BeforeMergeChecks {
		if !nonblank(check.Check) || !nonblank(check.Owner) || !nonblank(check.Timing) {
			return fmt.Errorf("before_merge_checks require a check, owner and timing")
		}
	}
	dependencies, _ := object.Get("depends_on").([]any)
	if dependencies == nil || slices.ContainsFunc(dependencies, func(item any) bool { return item == nil }) {
		return fmt.Errorf("depends_on must be an array of zero-based slice indices")
	}
	fields := []string{"title", "goal", "touched_paths", "in_scope", "out_of_scope", "done_when", "not_done_if", "required_verification", "depends_on"}
	if _, exists := object.Lookup("before_merge_checks"); exists {
		fields = append(fields, "before_merge_checks")
	}
	if !exactKeys(object, fields...) {
		return fmt.Errorf("unexpected keys in slice object")
	}
	return nil
}

func exactKeys(object *pyjson.Object, expected ...string) bool {
	return len(object.Fields) == len(expected) && !slices.ContainsFunc(object.Fields, func(field pyjson.Field) bool {
		return !slices.Contains(expected, field.Key)
	})
}

func dependencyOrder(contracts []contract, checkout *os.Root) ([]int, error) {
	// At most five contracts. Propagate reachability while visiting each
	// upstream slice so the same traversal orders and validates the batch.
	reachable := make([][]bool, len(contracts))
	for i := range reachable {
		reachable[i] = make([]bool, len(contracts))
	}
	active := make([]bool, len(contracts))
	done := make([]bool, len(contracts))
	order := make([]int, 0, len(contracts))
	var visit func(int) error
	visit = func(i int) error {
		if active[i] {
			return fmt.Errorf("dependency cycle at slice %d", i+1)
		}
		if done[i] {
			return nil
		}
		active[i] = true
		seen := make(map[int]bool)
		for _, upstream := range contracts[i].DependsOn {
			if upstream < 0 || upstream >= len(contracts) || upstream == i || seen[upstream] {
				return fmt.Errorf("invalid dependency %d on slice %d", upstream, i+1)
			}
			seen[upstream] = true
			if err := visit(upstream); err != nil {
				return err
			}
			reachable[i][upstream] = true
			for j, yes := range reachable[upstream] {
				reachable[i][j] = reachable[i][j] || yes
			}
		}
		active[i], done[i] = false, true
		order = append(order, i)
		return nil
	}
	for i := range contracts {
		if err := visit(i); err != nil {
			return nil, err
		}
	}
	caseInsensitive := foldedCheckout(checkout)
	for i, left := range contracts {
		for j := range i {
			if reachable[i][j] || reachable[j][i] {
				continue
			}
			for _, a := range left.TouchedPaths {
				for _, b := range contracts[j].TouchedPaths {
					if pathsOverlap(a, b, caseInsensitive, checkout) {
						return nil, fmt.Errorf("unordered slices %d and %d have overlapping paths %q and %q", j+1, i+1, b, a)
					}
				}
			}
		}
	}
	return order, nil
}

func pathsOverlap(a, b string, fold bool, checkout *os.Root) bool {
	leftParts, rightParts := strings.Split(a, "/"), strings.Split(b, "/")
	shared := min(len(leftParts), len(rightParts))
	matching := true
	for i := range shared {
		if leftParts[i] != rightParts[i] && (!fold || !strings.EqualFold(leftParts[i], rightParts[i])) {
			matching = false
			break
		}
	}
	if matching {
		return true
	}
	left, leftErr := checkout.Stat(strings.Join(leftParts[:shared], "/"))
	right, rightErr := checkout.Stat(strings.Join(rightParts[:shared], "/"))
	return leftErr == nil && rightErr == nil && os.SameFile(left, right)
}

func foldedCheckout(checkout *os.Root) bool {
	// .git exists in a configured checkout, including linked worktrees.
	// Stat both spellings to observe the filesystem's actual lookup behavior.
	dotGit, err := checkout.Lstat(".git")
	upper, upperErr := checkout.Lstat(".GIT")
	return err == nil && upperErr == nil && os.SameFile(dotGit, upper)
}
