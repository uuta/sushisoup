package slicer

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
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

const observationWords = `expect(?:ed|s)?|shows?|returns?|contains?|reports?|renders?|prints?|emits?|exits?|matches?|displays?|outputs?|appears?|fails?|passes?|remains?|changes?|equals?|includes?|rejects?|produces?|supports?|writes?|records?|uses?|creates?|loads?|accepts?|yields?|handles?|provides?|exposes?|blocks?|recognizes?|specifies|lists?|documents?|(?:is|are) (?:added|updated|documented|removed|committed|covered|stored)`

var observation = regexp.MustCompile(`(?i)\b(?:` + observationWords + `)\b`)
var vagueTarget = regexp.MustCompile(`(?i)^(?:verify|confirm|check|test|ensure|run|inspect)\s+(?:that\s+)?(?:everything|it|the changes?|the feature|the implementation|tests?|all tests|correctness)\s*(?:works?|passes?|correctly|as expected)?[.!]?$`)
var expectationClause = regexp.MustCompile(`(?i)\band\s+(?:confirm|verify|check|ensure)\s+(?:that\s+)?`)
var proseCheck = regexp.MustCompile(`(?i)^(?:verify|confirm|ensure|inspect|check|open|review|test|run|look)\b`)
var researchText = regexp.MustCompile(`(?i)\b(?:as (?:reading material|reference|background)|for (?:reference|review|inspection)|(?:reading|inspection|review|assessment) of|whether (?:to|we|the)|(?:findings|recommendations) (?:from|are|in)|existing (?:behavior|policy) only)\b`)
var externalPlace = regexp.MustCompile(`(?i)\b(?:issue (?:comments?|body|description|thread)|(?:github|issue|pr|pull request) comments?|slack|meeting|discussion)\b`)

const repositoryActors = `CLI|parser|handler|renderer|command|function|component|local tests?|adapter|service|script|source|config|code`

var repositoryActor = regexp.MustCompile(`(?i)\b(?:` + repositoryActors + `)\b`)
var repositoryBehavior = regexp.MustCompile(`(?i)\b(?:` + repositoryActors + `)\s+(?:(?:now|always|only|also|correctly)\s+)?(?:` + observationWords + `)\b`)
var investigation = regexp.MustCompile(`(?i)\b(?:investigat\w*|clarif\w*|decid\w*|decision|recommend\w*|audit|research\w*|discuss\w*|determin\w*|proposal|assess\w*)\b`)
var policySubject = regexp.MustCompile(`(?i)\b(?:policy|specification)\b`)
var readOnlyWork = regexp.MustCompile(`(?i)^(?:only\s+)?(?:read|inspect|review|study|audit|investigate|research|analy[sz]e|discuss|decide|recommend|determine|clarify|assess|survey|collect|summarize)\b`)
var noRepoChange = regexp.MustCompile(`(?i)\b(?:no (?:code|source|repo(?:sitory)?|file|worktree) (?:changes?|edits?|diff)|without (?:any )?(?:code|source|repo(?:sitory)?|file) (?:changes?|edits?)|(?:checkout|worktree|repository|code|source) (?:stays?|remains?) unchanged)\b`)
var coordinationOutcome = regexp.MustCompile(`(?i)\b(?:stakeholders?|consensus|agreement|agree(?:s|d)?|sign[ -]?off|approval decision|meeting|slack|recommendation|written decision|decision (?:is|has been) (?:recorded|made))\b`)

// A standalone grep invocation may search for a URL as data. Exclude shell
// substitutions, operators, and redirects outside literal arguments.
var literalURLSearch = regexp.MustCompile(`^grep(?:[ \t]+(?:'[^'\r\n]*'|"[^"\\$` + "`" + `\r\n]*"|[^\s'";|&<>()$` + "`" + `\\]+)+)+$`)
var remoteAddress = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s` + "`" + `<>"']+`)
var networkClient = regexp.MustCompile(`(?i)(?:^|[;|&` + "`" + `])\s*(?:[\w./-]+/)?(?:curl|wget|httpie|http|https|fetch|nc|ncat|ssh|scp|sftp)(?:$|[\s;|&])`)
var ciVariable = regexp.MustCompile(`(?i)\$\{?(?:[A-Z0-9_]*CI(?:_|[A-Z0-9_]*(?:URL|HOST|TOKEN))|[A-Z0-9_]*(?:PIPELINE|WORKFLOW|BUILD)_(?:URL|HOST|TOKEN))`)
var checkoutDiff = regexp.MustCompile(`(?i)\b(?:git diff|repo(?:sitory)? (?:diff|change)|(?:reviewable|committed|tracked) (?:diff|change|edit|file))\b`)

func nonblank(text string) bool { return strings.TrimSpace(text) != "" }

func contractText(text string) bool {
	return nonblank(text) && !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t' || unicode.Is(unicode.Bidi_Control, r)
	})
}

func validPath(name string) bool {
	return name != "." && path.Clean(name) == name && !strings.HasPrefix(name, "/") &&
		!drivePath.MatchString(name) && !strings.ContainsAny(name, "\\") && strings.TrimSpace(name) == name &&
		strings.IndexFunc(name, unicode.IsControl) < 0 && !slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
		return part == ".." || strings.EqualFold(part, ".git")
	})
}

func validVerification(text string) bool {
	text = strings.TrimSpace(text)
	if hostedCheck.MatchString(text) || tmpEvidence.MatchString(text) || vagueTarget.MatchString(text) || ciVariable.MatchString(text) {
		return false
	}
	command := text
	if localCommand.MatchString(text) {
		command = strings.Split(text, "`")[1]
	}
	concrete := concreteCommand(command)
	localSearch := concrete && literalURLSearch.MatchString(command)
	localAddress := false
	for _, address := range remoteAddress.FindAllString(text, -1) {
		target, err := url.Parse(address)
		if err != nil {
			return false
		}
		host := target.Hostname()
		loopback := strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
		if !loopback && !localSearch {
			return false
		}
		localAddress = localAddress || loopback
	}
	if networkClient.MatchString(text) && (!localAddress || strings.Contains(text, "$")) {
		return false
	}
	if concrete {
		return true
	}
	// A manual check can identify a local target and state the expected
	// observation in a separate clause without using a specific result verb.
	if clause := expectationClause.FindStringIndex(text); clause != nil && proseCheck.MatchString(text) {
		expected := strings.TrimSpace(text[clause[1]:])
		if vagueTarget.MatchString("verify " + expected) {
			return false
		}
		if nonblank(expected) && (localAddress || strings.ContainsAny(text[:clause[0]], "`/")) {
			return true
		}
	}
	return observation.MatchString(text) && (localAddress || strings.ContainsAny(text, "`/"))
}

var testPredicate = regexp.MustCompile(`^test\s+(?:![ \t]+)?-[bcdefghLprSstuwx]\s+\S+`)

func concreteCommand(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 || !commandName.MatchString(fields[0]) {
		return false
	}
	if fields[0] == "test" {
		return testPredicate.MatchString(text)
	}
	if proseCheck.MatchString(text) {
		return false
	}
	if len(fields) == 1 {
		return strings.Contains(fields[0], "/") || commandAction.MatchString(fields[0]) || standaloneCheck.MatchString(fields[0])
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
	if noRepoChange.MatchString(c.Goal) {
		return false
	}
	for _, outcome := range c.DoneWhen {
		if noRepoChange.MatchString(outcome) {
			return false
		}
	}
	// Reading a listed file only informs a decision. Require an acceptance
	// condition that describes the resulting checkout or software behavior.
	inspectionGoal := readOnlyWork.MatchString(strings.TrimSpace(c.Goal))
	for _, outcome := range c.DoneWhen {
		text := strings.TrimSpace(outcome)
		if readOnlyWork.MatchString(text) || researchText.MatchString(text) {
			continue
		}
		if externalPlace.MatchString(text) || coordinationOutcome.MatchString(text) {
			if repositoryBehavior.MatchString(text) {
				return true
			}
			continue
		}
		investigative := investigation.MatchString(text)
		policyOnly := investigative || policySubject.MatchString(text)
		hasTarget := false
		targetOutcome := false
		for _, name := range c.TouchedPaths {
			_, detail, found := strings.Cut(text, name)
			if found {
				hasTarget = true
				// A condition naming a changed file can describe its content
				// directly, independently of the choice of result verb.
				targetOutcome = targetOutcome || strings.ContainsAny(strings.TrimLeft(detail, "` :"), " \t")
			}
		}
		if checkoutDiff.MatchString(text) || targetOutcome && !investigative && !inspectionGoal ||
			observation.MatchString(text) && (hasTarget || repositoryActor.MatchString(text) || !policyOnly) {
			return true
		}
	}
	return false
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
	targets := make([][]sliceTarget, len(draft.Slices))
	for i, c := range draft.Slices {
		object, _ := list[i].(*pyjson.Object)
		if err := validateContract(c, object); err != nil {
			return draft, nil, fmt.Errorf("slice %d: %w", i+1, err)
		}
		for _, name := range c.TouchedPaths {
			target, err := resolveTarget(checkout, name)
			if err != nil {
				return draft, nil, fmt.Errorf("slice %d: invalid touched_paths entry %q: %w", i+1, name, err)
			}
			targets[i] = append(targets[i], target)
		}
	}
	order, err := dependencyOrder(draft.Slices, targets, foldedCheckout(checkout))
	return draft, order, err
}

func validateContract(c contract, object *pyjson.Object) error {
	if _, ok := object.Get("title").(string); !ok {
		return fmt.Errorf("expected a slice object with title and goal")
	}
	if _, ok := object.Get("goal").(string); !ok {
		return fmt.Errorf("expected a slice object with title and goal")
	}
	if !scopedTitle.MatchString(c.Title) || !contractText(c.Title) || !contractText(c.Goal) {
		return fmt.Errorf("expected a [scope] title and a non-empty goal without terminal controls")
	}
	lists := []struct {
		name  string
		items []string
	}{
		{"touched_paths", c.TouchedPaths}, {"in_scope", c.InScope}, {"out_of_scope", c.OutOfScope},
		{"done_when", c.DoneWhen}, {"not_done_if", c.NotDoneIf}, {"required_verification", c.RequiredVerification},
	}
	for _, list := range lists {
		if _, ok := object.Get(list.name).([]any); !ok || len(list.items) == 0 || slices.ContainsFunc(list.items, func(text string) bool { return !contractText(text) }) {
			return fmt.Errorf("%s must contain non-empty strings without terminal controls", list.name)
		}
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
		if !contractText(check.Check) || !contractText(check.Owner) || !contractText(check.Timing) {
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

func dependencyOrder(contracts []contract, targets [][]sliceTarget, caseInsensitive bool) ([]int, error) {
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
	for i, left := range targets {
		for j := range i {
			if reachable[i][j] || reachable[j][i] {
				continue
			}
			for _, a := range left {
				for _, b := range targets[j] {
					if pathsOverlap(a, b, caseInsensitive) {
						return nil, fmt.Errorf("unordered slices %d and %d have overlapping paths %q and %q", j+1, i+1, b.name, a.name)
					}
				}
			}
		}
	}
	return order, nil
}
