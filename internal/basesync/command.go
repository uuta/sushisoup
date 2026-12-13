package basesync

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func Command(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	child := runtimeenv.Configure(load, errout, runtimeenv.Environment.Child)
	return (&Runner{}).command(args, out, errout, child)
}
func (w *Runner) command(args []string, out, errout io.Writer, setup ...func() ([]string, bool)) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, "usage: sushisoup base-sync {diagnose|integrate|abort|push}")
		return 0
	}
	if len(args) == 0 || (args[0] != "diagnose" && args[0] != "integrate" && args[0] != "abort" && args[0] != "push") {
		fmt.Fprintln(errout, "usage: sushisoup base-sync {diagnose|integrate|abort|push}")
		return 2
	}
	command := args[0]
	fs := flag.NewFlagSet("base-sync "+command, flag.ContinueOnError)
	fs.SetOutput(errout)
	wt := fs.String("worktree", "", "issue worktree path")
	branch := fs.String("branch", "", "expected feature branch")
	managed := fs.String("default-branch", "", "managed checkout branch")
	remote := fs.String("remote", "origin", "remote name")
	var base string
	if command != "abort" {
		fs.StringVar(&base, "base", "", "PR base branch")
	}
	var noFetch, noSnapshot bool
	if command == "integrate" {
		fs.BoolVar(&noSnapshot, "no-snapshot", false, "skip copying dirty files aside")
	}
	if command == "diagnose" {
		fs.BoolVar(&noFetch, "no-fetch", false, "skip fetch")
	}
	normalized, valid := normalizeArgs(args[1:], fs)
	if !valid {
		fmt.Fprintln(errout, "invalid arguments")
		return 2
	}
	if e := fs.Parse(normalized); e != nil {
		if errors.Is(e, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		return 2
	}
	present := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { present[f.Name] = true })
	if !present["worktree"] || command != "abort" && !present["base"] || command != "diagnose" && !present["branch"] {
		fmt.Fprintln(errout, "missing required arguments")
		return 2
	}
	if len(setup) != 0 {
		var ok bool
		if w.Environment, ok = setup[0](); !ok {
			return 1
		}
	}
	var payload *pyjson.Object
	var e error
	decision := false
	switch command {
	case "diagnose":
		var d Diagnosis
		d, e = w.Diagnose(*wt, base, *remote, *branch, *managed, !noFetch, true)
		payload = d.object(true)
	case "integrate":
		var o MergeOutcome
		o, e = w.Integrate(*wt, base, *remote, *branch, *managed, true, !noSnapshot)
		payload = o.object()
		payload.Set("command", "integrate")
		decision = o.needsDecision()
		if decision {
			payload.Set("escalation", buildEscalationReport(o, ""))
		}
	case "abort":
		e = w.Abort(*wt, *branch, *managed, *remote)
		payload = pyjson.O("command", "abort", "status", "aborted")
	case "push":
		var b string
		b, e = w.Push(*wt, base, *branch, *managed, *remote)
		payload = pyjson.O("branch", b, "command", "push", "status", "pushed")
	}
	if e != nil {
		var pe *reviewprotocol.Error
		if errors.As(e, &pe) && (pe.Class == "BaseSyncError" || pe.Class == "GitExecutionError") {
			fmt.Fprintln(errout, "ERROR: "+pe.Message)
		} else if errors.As(e, &pe) {
			fmt.Fprintf(errout, "ERROR: %s: %s\n", pe.Class, pe.Message)
		} else {
			fmt.Fprintln(errout, "ERROR: "+e.Error())
		}
		return 1
	}
	data, e := pyjson.Encode(payload, pyjson.ASCIIIndent)
	if e != nil {
		fmt.Fprintln(errout, e)
		return 1
	}
	fmt.Fprintln(out, string(data))
	if decision {
		return 2
	}
	return 0
}

// argparse accepts unique long-option prefixes and negative numeric operands,
// but does not consume another option as a string value.
var negativeNumber = regexp.MustCompile(`^-(?:[0-9]+|[0-9]*\.[0-9]+)$`)

func normalizeArgs(args []string, fs *flag.FlagSet) ([]string, bool) {
	out := []string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-h" {
			arg = "--help"
		}
		if !strings.HasPrefix(arg, "--") {
			return nil, false
		}
		name, value, equals := strings.Cut(arg[2:], "=")
		if name == "help" && !equals {
			out = append(out, "-h")
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			fs.VisitAll(func(candidate *flag.Flag) {
				if strings.HasPrefix(candidate.Name, name) {
					if f != nil {
						name = ""
					}
					f = candidate
				}
			})
			if f == nil || name == "" {
				return nil, false
			}
		}
		if f.Name == "no-fetch" || f.Name == "no-snapshot" {
			if equals {
				return nil, false
			}
			out = append(out, "--"+f.Name)
			continue
		}
		if !equals {
			i++
			if i >= len(args) {
				return nil, false
			}
			value = args[i]
			if strings.HasPrefix(value, "-") && value != "-" && !negativeNumber.MatchString(value) {
				return nil, false
			}
		}
		out = append(out, "--"+f.Name+"="+value)
	}
	return out, true
}
