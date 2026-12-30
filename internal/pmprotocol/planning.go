package pmprotocol

import (
	"regexp"
	"slices"
	"strconv"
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
var diffArgument = regexp.MustCompile(`(?:` + quotedCommandArg.String() + `|[^[:space:]'"\\])+`)
var patchOption = regexp.MustCompile(`^-(?:[abDsRwWz]*[puU]|-unified(?:=|$))`)
var proofCookieHeader = regexp.MustCompile(`(?i)\b(cookie["']?[ \t]*:[ \t]*)[^\r\n]+`)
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
	// The diff can prove tree properties through its status or summary.
	// A patch or a plain diff still exposes source text.
	args, _, _ := strings.Cut(procedure[diff[1]:], "`")
	treeCheck := false
	for _, word := range diffArgument.FindAllString(args, -1) {
		// Git receives the word without shell quotes, including a quoted --.
		// Shell operators only end the scan when they appear unquoted.
		arg := quotedCommandArg.ReplaceAllStringFunc(word, func(fragment string) string {
			if fragment[0] == '\\' {
				return fragment[1:]
			}
			return fragment[1 : len(fragment)-1]
		})
		switch {
		case arg == "--", word == "&&", word == "||", word == ";", word == "|":
			return !treeCheck
		case patchOption.MatchString(arg), arg == "--patch", arg == "--patch-with-stat", arg == "--patch-with-raw", arg == "--binary":
			return true
		case slices.Contains([]string{"--check", "--name-status", "--stat", "--raw", "--summary", "--name-only", "--numstat", "--shortstat"}, arg):
			treeCheck = true
		case arg == "--exit-code":
			treeCheck = treeCheck || exitAssertion.MatchString(expected)
		}
	}
	return !treeCheck
}

func validateProofMatrix(instructions string) error {
	_, section, found := strings.Cut("\n"+strings.ReplaceAll(instructions, "\r\n", "\n"), "\nProof Matrix:\n")
	if !found {
		return planningError("missing Proof Matrix section")
	}
	block := strings.TrimSpace(section)
	body, fenced := strings.CutPrefix(block, "```json\n")
	body, closed := strings.CutSuffix(body, "\n```")
	if !fenced || !closed {
		return planningError("Proof Matrix requires a fenced JSON block")
	}
	value, decodeErr := pyjson.Decode([]byte(body))
	if decodeErr != nil {
		return planningError("Proof Matrix JSON block is malformed")
	}
	rows, ok := value.([]any)
	if !ok || len(rows) == 0 {
		return planningError("Proof Matrix JSON block must contain a non-empty array")
	}
	proven := make(map[string]bool)
	var surfaces []string
	for _, value := range rows {
		row := Object(value)
		surface := strings.TrimSpace(Text(row, "surface"))
		if !validProofRow(row) {
			return proofMatrixError("each row requires non-empty surface, required_behavioral_proof and regression_anchor fields", surface)
		}
		procedure, expected, hasAssertion := strings.Cut(Text(row, "required_behavioral_proof"), " => ")
		if !hasAssertion {
			return proofMatrixError("proof is missing the ` => ` separator", surface)
		}
		if !nonemptyText(expected) {
			return proofMatrixError("proof requires an observable assertion after the ` => ` separator", surface)
		}
		procedure = strings.TrimSpace(procedure)
		if len(strings.Fields(procedure)) <= 1 && !namedTest.MatchString(procedure) {
			return proofMatrixError("procedure is not concrete", surface)
		}
		if _, seen := proven[surface]; !seen {
			surfaces = append(surfaces, surface)
		}
		proven[surface] = proven[surface] || !sourceOnlyProof(procedure, strings.TrimSpace(expected))
	}
	for _, surface := range surfaces {
		if !proven[surface] {
			return proofMatrixError("only source inspection", surface)
		}
	}
	return nil
}

func proofMatrixError(rule, surface string) error {
	message := "Proof Matrix " + rule
	if surface != "" {
		safe := proofCookieHeader.ReplaceAllString(surface, "${1}[REDACTED]")
		label := []rune(redact.Credentials(safe))
		message += " for surface " + strconv.Quote(string(label[:min(len(label), 200)]))
	}
	return planningError(message)
}
