package slicer

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/uuta/sushisoup/internal/pyjson"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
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
var readOnlyWork = regexp.MustCompile(`(?i)^(?:only\s+)?(?:read|inspect|review|study|audit|investigate|research|analy[sz]e|discuss|decide|recommend|determine|clarify|assess|survey|collect|summarize)\b`)
var noRepoChange = regexp.MustCompile(`(?i)\b(?:no (?:code|source|repo(?:sitory)?|file|worktree) (?:changes?|edits?|diff)|without (?:any )?(?:code|source|repo(?:sitory)?|file) (?:changes?|edits?)|(?:checkout|worktree|repository|code|source) (?:stays?|remains?) unchanged)\b`)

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

var vagueTarget = regexp.MustCompile(`(?i)^(?:verify|confirm|check|test|ensure|run|inspect)\s+(?:that\s+)?(?:everything|it|the changes?|the feature|the implementation|tests?|all tests|correctness)\s*(?:works?|passes?|correctly|as expected)?[.!]?$`)
var hostedCheck = regexp.MustCompile(`(?i)\b(?:github actions|github checks?|hosted (?:ci|workflow|pipeline)|ci-only|statuscheckrollup|check-runs|check-suites|workflow runs?|pipeline runs?|ci (?:job|run|workflow|check|status|pipeline|result|dashboard)|checks tab|(?:ci|pipeline|workflow|checks)\s+(?:is |are )?(?:green|passing|passes|succeeds|success(?:ful)?)\b)`)
var ciVariable = regexp.MustCompile(`(?i)\$\{?(?:[A-Z0-9_]*CI(?:_|[A-Z0-9_]*(?:URL|HOST|TOKEN))|[A-Z0-9_]*(?:PIPELINE|WORKFLOW|BUILD)_(?:URL|HOST|TOKEN))`)
var tmpEvidence = regexp.MustCompile(`^(?:\./|/)?tmp(?:/|$)`)
var codeSpans = regexp.MustCompile("\x60+([^\x60]+)\x60+")

// Command options, task subcommands and explicit executable paths are PATH-independent.
var concreteCLI = regexp.MustCompile(`^(?:\./[^\x00]+|git\x00ls-files(?:\x00|$)|(?:[\w./-]+/)?[a-z_][\w+-]*\x00(?:run\x00|test(?:\x00|$)|(?:[^\x00]*\x00)*--?[\w-]))`)

func validVerification(text string, checkout *os.Root, touched []string) bool {
	markdown := []byte(text)
	shellLocal, blocked := shellCheck(text, false, markdown)
	local := shellLocal
	for _, span := range codeSpans.FindAllStringSubmatchIndex(text, -1) {
		if !shellLocal || markdown[span[0]] != 0 {
			ok, bad := shellCheck(text[span[2]:span[3]], false, nil)
			local, blocked = local || ok, blocked || bad
		}
	}
	return !blocked && !vagueTarget.MatchString(strings.TrimSpace(text)) && (local || !hostedCheck.MatchString(text) && !ciVariable.MatchString(text) && slices.ContainsFunc(strings.Fields(text), func(word string) bool {
		name := strings.TrimRight(strings.TrimPrefix(strings.Trim(word, "`'\"()[]<>,:;!?"), "./"), "./")
		_, err := checkout.Stat(name)
		return validPath(name) && !tmpEvidence.MatchString(name) && (err == nil || slices.Contains(touched, name))
	}))
}

// Parse shell syntax without running commands. Hide shell comments and quoted
// data from the Markdown span scan when the item is a standalone shell check.
func shellCheck(text string, remoteProxy bool, markdown []byte) (local, blocked bool) {
	tree, err := syntax.NewParser(syntax.KeepComments(markdown != nil)).Parse(strings.NewReader(text), "")
	if err != nil {
		return
	}
	cfg := &expand.Config{Env: expand.FuncEnviron(func(string) string { return "$unknown" })}
	exports := map[string]string{}
	syntax.Walk(tree, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Comment, *syntax.SglQuoted, *syntax.DblQuoted:
			if _, comment := n.(*syntax.Comment); markdown != nil && (comment || local) {
				clear(markdown[n.Pos().Offset():n.End().Offset()])
			}
		case *syntax.ParamExp:
			blocked = blocked || ciVariable.MatchString("$"+n.Param.Value)
		case *syntax.Stmt:
			switch call := n.Cmd.(type) {
			case *syntax.DeclClause:
				for _, a := range call.Args {
					if call.Variant.Value == "export" && a.Name != nil && !a.Naked {
						exports[a.Name.Value] = a.Name.Value + "=" + literal(cfg, a.Value)
					}
				}
			case *syntax.CallExpr:
				args := slices.Collect(maps.Values(exports))
				for _, a := range call.Assigns {
					args = append(args, a.Name.Value+"="+literal(cfg, a.Value))
				}
				for _, word := range call.Args {
					args = append(args, literal(cfg, word))
				}
				command, bad := invocation(strings.Join(args, "\x00"), remoteProxy)
				temporary := slices.ContainsFunc(args, tmpEvidence.MatchString) || slices.ContainsFunc(n.Redirs, func(r *syntax.Redirect) bool {
					return r.Op == syntax.RdrIn && tmpEvidence.MatchString(literal(cfg, r.Word))
				})
				local, blocked = local || command && !temporary, blocked || bad
			}
		}
		return !blocked
	})
	return
}

func literal(cfg *expand.Config, word *syntax.Word) string {
	value, err := expand.Literal(cfg, word)
	if err != nil {
		return "$unknown"
	}
	return value
}

// Match wrapper prefixes on argv boundaries, including timeout's duration.
var wrapper = regexp.MustCompile(`^(?:(?:(?i:(?:https?|ftp|all)_proxy)=([^\x00]*)|\w+=[^\x00]*)\x00|(?:[^\x00]*/)?(?:(?:env|command|exec|nohup|nice|sudo|stdbuf)\x00(?:(?:-u|-g|-C|--unset|--chdir|--user|--group)\x00[^\x00]*\x00|-[^\x00]*\x00)*|timeout\x00(?:(?:-k|-s|--kill-after|--signal)\x00[^\x00]*\x00|-[^\x00]*\x00)*[^\x00]+\x00))`)
var shellPayload = regexp.MustCompile(`^(?:sh|bash|dash|zsh|ksh)\x00(?:-[a-zA-Z]+\x00)*-[a-zA-Z]*c[a-zA-Z]*\x00([^\x00]*)`)
var hostedCommand = regexp.MustCompile(`^gh\x00(?:run|workflow|api|pr|issue|release)(?:\x00|$)`)

func invocation(argv string, remoteProxy bool) (bool, bool) {
	for prefix := wrapper.FindStringSubmatch(argv); prefix != nil; prefix = wrapper.FindStringSubmatch(argv) {
		remoteProxy = remoteProxy || prefix[1] != "" && !loopback(prefix[1])
		argv = argv[len(prefix[0]):]
	}
	command, args, _ := strings.Cut(argv, "\x00")
	name := path.Base(command)
	normalized := name + "\x00" + args
	switch name {
	case "curl", "wget", "httpie", "http", "https", "fetch", "nc", "ncat", "ssh", "scp", "sftp":
		return true, remoteProxy || !localNetwork(name, args)
	}
	if payload := shellPayload.FindStringSubmatch(normalized); payload != nil {
		return shellCheck(payload[1], remoteProxy, nil)
	}
	return concreteCLI.MatchString(argv), hostedCommand.MatchString(normalized)
}

// Both option scans use NUL separators to preserve argv boundaries.
var sshPrefix = regexp.MustCompile(`^(?:-[46AaCfGgKkMNnqsTtVvXxYy]*(?:[bBcDEeFIiJLlmOopQRSWw](?:\x00)?[^\x00]+)?\x00)*(?:--\x00)?`)
var sshRoute = regexp.MustCompile(`(?i)(?:^|\x00)-[46AaCfGgKkMNnqsTtVvXxYy]*(?:o\x00?(hostname|proxycommand|proxyjump)\s*[= ]\s*|([JFW])\x00?)([^\x00]+)`)
var webArg = regexp.MustCompile(`\x00(?:(--(?:config|connect-to|resolve|input-file)(?:=|\x00)[^\x00]*|-[46fIsSLqv]*K[^\x00]*)|(?:--(?:url|proxy|preproxy)(?:=|\x00)|-[46fIsSLqv]*x\x00?)([^\x00]*)|--(?:connect-timeout|max-time|timeout|retry(?:-delay|-max-time)?|header|request|data(?:-raw|-binary|-urlencode)?|output|user|user-agent|noproxy|proxy-user|cacert)(?:=|\x00)[^\x00]*|-[46fIsSLqv]*[XHdmAuoOT](?:\x00)?[^\x00]*|--?[^\x00]*|([^\x00]+))`)

func localNetwork(client, args string) bool {
	if client == "ssh" || client == "sftp" {
		prefix := sshPrefix.FindString(args)
		host, rest, _ := strings.Cut(args[len(prefix):], "\x00")
		override := ""
		// OpenSSH also accepts options immediately following the host.
		for _, route := range sshRoute.FindAllStringSubmatch(prefix+"\x00"+sshPrefix.FindString(rest+"\x00"), -1) {
			if strings.EqualFold(route[1], "hostname") {
				override = cmp.Or(override, route[3])
			} else if !strings.EqualFold(route[3], "none") && (route[2] == "F" || strings.EqualFold(route[1], "proxycommand") || !loopback(route[3])) {
				return false
			}
		}
		return host != "" && loopback(cmp.Or(override, host))
	}
	hostSeen := false
	return !slices.ContainsFunc(webArg.FindAllStringSubmatch("\x00"+args, -1), func(arg []string) bool {
		target := cmp.Or(arg[2], arg[3])
		port := (client == "nc" || client == "ncat") && hostSeen && arg[3] != "" && strings.Trim(arg[3], "0123456789") == ""
		hostSeen = hostSeen || arg[3] != ""
		return arg[1] != "" || target != "" && !port && !loopback(target)
	})
}

func loopback(address string) bool {
	bare, qualified, _ := strings.Cut(address, "://")
	target, err := url.Parse("//" + cmp.Or(qualified, bare))
	return err == nil && (strings.EqualFold(target.Hostname(), "localhost") || net.ParseIP(target.Hostname()).IsLoopback())
}

func implementation(c contract) bool {
	if noRepoChange.MatchString(c.Goal) || slices.ContainsFunc(c.DoneWhen, noRepoChange.MatchString) {
		return false
	}
	return !readOnlyWork.MatchString(strings.TrimSpace(c.Goal)) || slices.ContainsFunc(c.TouchedPaths, func(name string) bool {
		mention := regexp.MustCompile("(?:^|[\\s\x60\"'(<])" + regexp.QuoteMeta(name) + "(?:$|[\\s\x60\"'<>),:;]|[.!?](?:$|\\s))")
		return slices.ContainsFunc(c.DoneWhen, mention.MatchString)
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
	targets := make([][]sliceTarget, len(draft.Slices))
	for i, c := range draft.Slices {
		object, _ := list[i].(*pyjson.Object)
		if err := validateContract(c, object, checkout); err != nil {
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

func validateContract(c contract, object *pyjson.Object, checkout *os.Root) error {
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
	if slices.ContainsFunc(c.RequiredVerification, func(text string) bool { return !validVerification(text, checkout, c.TouchedPaths) }) {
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
