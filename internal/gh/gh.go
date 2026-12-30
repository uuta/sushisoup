// Package gh provides bounded CLI calls and the GraphQL rate limit REST fallback.
package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/runtimeenv"
)

var Timeout = 30 * time.Second
var WaitDelay = 2 * time.Second

type Func func([]string) Result

func (f Func) Run(args []string) Result { return f(args) }

type Result struct {
	Out, Err  string
	Code      int
	synthetic bool
}

// HasTextStreams distinguishes an actual exit status from timeout/launch failures.
func (r Result) HasTextStreams() bool { return !r.synthetic }

func execute(ctx context.Context, args []string, environment []string) Result {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	cmd := runtimeenv.Command(ctx, environment, "gh", args...)
	cmd.WaitDelay = WaitDelay
	var out, errout bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errout
	e := cmd.Run()
	r := Result{Out: out.String(), Err: errout.String()}
	if e != nil {
		r.Code = 1
		if ctx.Err() != nil {
			r.Code = 124
			r.synthetic = true
			r.Err = "timed out after 30s: gh " + strings.Join(args, " ")
		} else if errors.Is(e, exec.ErrWaitDelay) && cmd.ProcessState != nil {
			r.Code = cmd.ProcessState.ExitCode()
		} else if x, ok := e.(*exec.ExitError); ok {
			r.Code = x.ExitCode()
		} else {
			r.Code = 127
			r.synthetic = true
			r.Err = fmt.Sprintf("could not run gh: %v", e)
		}
	}
	return r
}
func Run(args []string) Result { return WithEnvironment(nil).Run(args) }

func WithEnvironment(environment []string) Func {
	return WithContext(context.Background(), environment)
}

func WithContext(ctx context.Context, environment []string) Func {
	return func(args []string) Result {
		return run(args, func(argv []string) Result { return execute(ctx, argv, environment) })
	}
}
func run(args []string, exec func([]string) Result) Result {
	r := exec(args)
	lower := strings.ToLower(r.Err)
	if r.Code == 0 || !strings.Contains(lower, "graphql") || !strings.Contains(lower, "rate limit") {
		return r
	}
	fallbackArgs, fields, listing, limit, ok := restArgs(args)
	if !ok {
		return r
	}
	projector := len(args) == 7 && args[0] == "issue" && args[1] == "view" && args[3] == "--repo" && args[5] == "--json" && args[6] == "labels"
	fallback := exec(fallbackArgs)
	if fallback.Code == 124 && !projector {
		fallback.Out = ""
		fallback.Err = "timed out after 30s: gh " + strings.Join(args, " ")
	}
	if fallback.Code != 0 {
		return fallback
	}
	malformed := func() Result { return Result{Code: 1, Err: "REST issue read returned malformed data"} }
	var raw any
	if json.Unmarshal([]byte(fallback.Out), &raw) != nil {
		return malformed()
	}
	project := func(v any) (map[string]any, bool) {
		row, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if projector {
			for _, key := range []string{"html_url", "state", "labels"} {
				if _, ok := row[key]; !ok {
					return nil, false
				}
			}
			return map[string]any{"labels": row["labels"]}, true
		}
		url, hasURL := row["html_url"]
		state, isString := row["state"].(string)
		if !hasURL || !isString {
			return nil, false
		}
		row["url"] = url
		row["state"] = strings.ToUpper(state)
		if row["body"] == nil || row["body"] == "" {
			row["body"] = ""
		}
		out := map[string]any{}
		for _, key := range fields {
			v, ok := row[key]
			if !ok {
				return nil, false
			}
			out[key] = v
		}
		return out, true
	}
	var data any
	if listing {
		pages, ok := raw.([]any)
		if !ok {
			return malformed()
		}
		rows := []any{}
		for _, page := range pages {
			items, ok := page.([]any)
			if !ok {
				return malformed()
			}
			for _, item := range items {
				row, ok := item.(map[string]any)
				if !ok {
					return malformed()
				}
				if _, pr := row["pull_request"]; !pr {
					rows = append(rows, row)
				}
			}
		}
		if limit < 0 {
			limit = max(0, len(rows)+limit)
		}
		rows = rows[:min(limit, len(rows))]
		out := []any{}
		for _, row := range rows {
			p, ok := project(row)
			if !ok {
				return malformed()
			}
			out = append(out, p)
		}
		data = out
	} else {
		row, ok := raw.(map[string]any)
		if !ok {
			return malformed()
		}
		if _, pr := row["pull_request"]; pr {
			return Result{Code: 1, Err: "requested issue is a pull request"}
		}
		p, ok := project(row)
		if !ok {
			return malformed()
		}
		data = p
	}
	b, e := json.Marshal(data)
	if e != nil {
		return malformed()
	}
	return Result{Out: string(b)}
}
func restArgs(args []string) (argv, fields []string, listing bool, limit int, ok bool) {
	if len(args) < 2 || args[0] != "issue" || (args[1] != "view" && args[1] != "list") {
		return
	}
	option := func(name, def string) string {
		for i, a := range args {
			if a == name && i+1 < len(args) {
				return args[i+1]
			}
		}
		return def
	}
	for _, a := range args {
		if a == "--jq" {
			return
		}
	}
	repo := option("--repo", "")
	jsonFields := option("--json", "")
	if repo == "" || jsonFields == "" {
		return
	}
	pinnedHost := false
	if trimmed, hasHost := strings.CutPrefix(repo, ResidualHost+"/"); hasHost {
		if trimmed == "" {
			return
		}
		repo, pinnedHost = trimmed, true
	}
	fields = strings.Split(jsonFields, ",")
	for _, f := range fields {
		switch f {
		case "number", "title", "url", "labels", "body", "state":
		default:
			return
		}
	}
	listing = args[1] == "list"
	endpoint := "repos/" + repo + "/issues"
	if !listing {
		if len(args) < 3 || args[2] == "" || strings.Trim(args[2], "0123456789") != "" {
			return
		}
		endpoint += "/" + args[2]
	}
	argv = []string{"api", "--method", "GET", endpoint}
	if pinnedHost {
		argv = []string{"api", "--hostname", ResidualHost, "--method", "GET", endpoint}
	}
	limit = 30
	if listing {
		var e error
		limit, e = strconv.Atoi(option("--limit", "30"))
		if e != nil {
			return
		}
		argv = append(argv, "--paginate", "--slurp", "-f", "per_page=100", "-f", "state="+option("--state", "open"))
		if label := option("--label", "\x00"); label != "\x00" {
			argv = append(argv, "-f", "labels="+label)
		}
	}
	ok = true
	return
}
