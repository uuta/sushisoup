package pmprotocol

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/redact"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const (
	PlanningCandidate  = "planning_candidate"
	PlanningPrimary    = "planning_primary"
	PlanningChallenger = "planning_challenger"
	PlanningSynthesis  = "planning_synthesis"
)

// ChallengerPolicy reads only the immutable input snapshot. A malformed or
// same-model policy takes the original single-call path.
func ChallengerPolicy(kind string, input *pyjson.Object, primaryPolicy func() []string) []string {
	values, _ := input.Get("challenger_policy").([]any)
	if kind != "planning" || len(values) != 3 {
		return nil
	}
	policy := make([]string, len(values))
	for i, value := range values {
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" || strings.TrimSpace(text) != text {
			return nil
		}
		policy[i] = text
	}
	switch policy[0] {
	case "codex", "claude", "opencode", "agy", "sakana":
		primary := primaryPolicy()
		if policy[0] != primary[0] || policy[1] != primary[1] {
			return policy
		}
	}
	return nil
}

func planningError(message string) error {
	return reviewprotocol.NewError(reviewprotocol.ClassValueError, message)
}

func hasFields(o *pyjson.Object, fields ...string) bool {
	if len(o.Fields) != len(fields) {
		return false
	}
	for _, field := range fields {
		if _, ok := o.Lookup(field); !ok {
			return false
		}
	}
	return true
}

func nonemptyText(v any) bool {
	s, ok := v.(string)
	return ok && pytext.Strip(s) != ""
}

func textList(v any) bool {
	values, ok := v.([]any)
	if !ok {
		return false
	}
	for _, value := range values {
		if !nonemptyText(value) {
			return false
		}
	}
	return true
}

func validatePlanningCandidate(value any) (*pyjson.Object, error) {
	result := Object(value)
	if !hasFields(result, "action", "summary", "minimal_approach", "touched_paths", "unrequested_scope_to_avoid", "proof_matrix", "human_attention_reason") ||
		!slices.Contains(Actions["planning"], Text(result, "action")) ||
		!nonemptyText(result.Get("summary")) || !nonemptyText(result.Get("minimal_approach")) ||
		!textList(result.Get("touched_paths")) || !textList(result.Get("unrequested_scope_to_avoid")) {
		return nil, planningError("invalid planning candidate fields")
	}
	reason := result.Get("human_attention_reason")
	if (reason != nil || Text(result, "action") == "human_attention") && !nonemptyText(reason) {
		return nil, planningError("planning candidate human_attention requires a specific reason")
	}
	rows, ok := result.Get("proof_matrix").([]any)
	if !ok {
		return nil, planningError("planning candidate proof_matrix must be an array")
	}
	for _, row := range rows {
		if !validProofRow(Object(row)) {
			return nil, planningError("invalid planning candidate proof_matrix row")
		}
	}
	return result, nil
}

func validProofRow(row *pyjson.Object) bool {
	return hasFields(row, "surface", "required_behavioral_proof", "regression_anchor") &&
		nonemptyText(row.Get("surface")) && nonemptyText(row.Get("required_behavioral_proof")) &&
		nonemptyText(row.Get("regression_anchor"))
}

// Recognize Git's global options before the subcommand, including quoted worktree paths.
const gitGlobalOption = `(?:(?:-[Cc][[:space:]]+|--[[:alnum:]-]+=)(?:"[^"]*"|'[^']*'|[^[:space:]"']+)+|--[[:alnum:]-]+)[[:space:]]+`
const proofCommandStart = `(?i)^(?:run[[:space:]]+)?\x60?(?:rtk[[:space:]]+)?`
const proofGitCommand = `git[[:space:]]+(?:` + gitGlobalOption + `)*`
const proofSourceFile = `[^[:space:]\x60]+\.(?:go|rs|py|js|jsx|ts|tsx|java|swift|kt|c|cpp|sql|rb|php|cs)\b`

var inspectionCommand = regexp.MustCompile(proofCommandStart + `(?:rg|grep|cat|sed|awk|` + proofGitCommand + `(?:show|grep))\b`)
var diffCommand = regexp.MustCompile(proofCommandStart + proofGitCommand + `diff\b`)
var exitAssertion = regexp.MustCompile(`(?i)\b(?:exit(?:s|ed)?|return code)\b`)
var sourceInspection = regexp.MustCompile(`(?i)^(?:(?:assert|verify|check) (?:only )?(?:that )?)?(?:` +
	`(?:grep|inspect|read|check|scan|search|open) (?:the )?(?:source(?:[- ](?:code|text|files?|content))?|AST|implementation code|(?:implementation|(?:git )?diff) (?:text|contents?)|file contents?)\b|` +
	`(?:the )?(?:source(?:[- ](?:code|text|files?|content))?|implementation (?:text|code)|file contents?)\b[^;]*?\b(?:contains?|includes?|matches?|declares?|defines?)\b|` +
	`static (?:inspection|analysis)\b)`)
var sourceFileRead = regexp.MustCompile(`(?i)^(?:open|read|scan|check|inspect) (?:the file )?\x60?` + proofSourceFile + `\x60?$`)
var sourceFileCheck = regexp.MustCompile(`(?i)^(?:open|read|scan|check|inspect|assert|verify|match)\b[^;]*?` + proofSourceFile + `[^;]*?\b(?:contains?|includes?|matches?|declares?|defines?)\b`)
var namedTest = regexp.MustCompile(`^(?:\x60)?(?:[[:alnum:]_./]+[.:])?(?:Test[A-Z_]|test_)[[:alnum:]_]*(?:\x60)?$`)

func sourceOnlyProof(procedure, expected string) bool {
	if inspectionCommand.MatchString(procedure) || sourceInspection.MatchString(procedure) ||
		sourceFileRead.MatchString(procedure) || sourceFileCheck.MatchString(procedure) ||
		sourceInspection.MatchString(expected) || sourceFileCheck.MatchString(expected) {
		return true
	}
	diff := diffCommand.FindStringIndex(procedure)
	if diff == nil {
		return false
	}
	args, _, _ := strings.Cut(procedure[diff[1]:], "`")
	return !treeDiffProof(args, expected)
}

// Read a shell word as adjacent literal, quoted, or escaped fragments. Keep
// the plan's revision placeholders (such as <base>) as ordinary arguments.
var diffPlaceholder = regexp.MustCompile(`^<[[:alnum:]_-]+>(?:[[:space:]]|$)`)
var diffWordPart = regexp.MustCompile(`^(?:'([^']*)'|"((?:\\.|[^"\\])*)"|\\([^\r\n])|([^[:space:]'"\\;&|<>()]+))`)
var doubleQuoteEscape = regexp.MustCompile(`\\([$"\\])`)
var shortPatchOption = regexp.MustCompile(`^-[abRzwWs]*[puU]`)

func diffWord(args string) (string, string) {
	if placeholder := diffPlaceholder.FindString(args); placeholder != "" {
		word, _, _ := strings.Cut(args, ">")
		return word + ">", args[len(word)+1:]
	}
	var word strings.Builder
	for {
		part := diffWordPart.FindStringSubmatch(args)
		if part == nil {
			return word.String(), args
		}
		word.WriteString(part[1] + doubleQuoteEscape.ReplaceAllString(part[2], "${1}") + part[3] + part[4])
		args = args[len(part[0]):]
	}
}

func treeDiffProof(args, expected string) bool {
	treeCheck, optionValue := false, false
	for {
		args = strings.TrimLeft(args, " \t\r")
		if args == "" || strings.ContainsRune(";&|)\n", rune(args[0])) {
			return treeCheck
		}
		arg, rest := diffWord(args)
		if args == rest {
			if args[0] != '>' && args[0] != '<' {
				return false
			}
			// A redirection target is not an argument to Git.
			target := strings.TrimLeft(args, "<>")
			if target != "" && strings.ContainsRune("&|", rune(target[0])) {
				target = target[1:]
			}
			target = strings.TrimLeft(target, " \t")
			_, args = diffWord(target)
			if args == target {
				return false
			}
			continue
		}
		args = rest
		if optionValue {
			optionValue = false
			continue
		}
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--":
			return treeCheck
		case "--patch", "--patch-with-stat", "--patch-with-raw", "--unified", "--binary":
			return false
		case "--check", "--name-status", "--stat", "--raw", "--summary", "--name-only", "--numstat", "--shortstat":
			treeCheck = true
		case "--exit-code":
			treeCheck = treeCheck || exitAssertion.MatchString(expected)
		}
		switch arg {
		case "-S", "-G", "-I", "-O", "--find-object", "--diff-filter", "--rotate-to", "--skip-to", "--output", "--diff-algorithm":
			optionValue = true
		}
		if shortPatchOption.MatchString(arg) {
			return false
		}
	}
}

func proofSurfaceError(rule, surface string) error {
	surface = strings.TrimSpace(redact.Credentials(surface))
	if surface == "" {
		return planningError("Proof Matrix: " + rule)
	}
	label := []rune(surface)
	if len(label) > 200 {
		label = label[:200]
	}
	return planningError(fmt.Sprintf("Proof Matrix: %s for surface %q", rule, string(label)))
}

func validateProofMatrix(instructions string) error {
	_, section, found := strings.Cut("\n"+strings.ReplaceAll(instructions, "\r\n", "\n"), "\nProof Matrix:\n")
	if !found {
		return planningError("Proof Matrix: missing section")
	}
	block := strings.TrimSpace(section)
	body, fenced := strings.CutPrefix(block, "```json\n")
	body, closed := strings.CutSuffix(body, "\n```")
	if !fenced || !closed {
		return planningError("Proof Matrix: broken JSON block")
	}
	value, decodeErr := pyjson.Decode([]byte(body))
	rows, ok := value.([]any)
	if decodeErr != nil || !ok || len(rows) == 0 {
		return planningError("Proof Matrix: broken JSON block")
	}
	proven := make(map[string]bool)
	var surfaces []string
	for _, value := range rows {
		row := Object(value)
		surface := strings.TrimSpace(Text(row, "surface"))
		procedure, expected, hasAssertion := strings.Cut(Text(row, "required_behavioral_proof"), " => ")
		procedure = strings.TrimSpace(procedure)
		switch {
		case !validProofRow(row):
			return proofSurfaceError("invalid row fields", surface)
		case !hasAssertion:
			return proofSurfaceError(`missing " => " separator`, surface)
		case !nonemptyText(expected):
			return proofSurfaceError("missing observable assertion", surface)
		case len(strings.Fields(procedure)) <= 1 && !namedTest.MatchString(procedure):
			return proofSurfaceError("procedure not concrete", surface)
		}
		if _, seen := proven[surface]; !seen {
			surfaces = append(surfaces, surface)
		}
		proven[surface] = proven[surface] || !sourceOnlyProof(procedure, strings.TrimSpace(expected))
	}
	for _, surface := range surfaces {
		if !proven[surface] {
			return proofSurfaceError("only source inspection", surface)
		}
	}
	return nil
}
