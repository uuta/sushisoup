package projector

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

type Dependencies struct {
	commandContext context.Context
	setup          func() (Dependencies, bool)
	Environment    []string
	Lookup         func(string) string
	Open           func(context.Context) (Store, store.Identity, error)
	GH             GitHub
	Now            func() time.Time
}
type reposFlag []string

func (r *reposFlag) String() string     { return strings.Join(*r, ",") }
func (r *reposFlag) Set(v string) error { *r = append(*r, v); return nil }

func Command(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	configure := runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) Dependencies {
		child := env.Child()
		return Dependencies{commandContext: env.CommandContext(), Lookup: env.Get, GH: gh.WithContext(env.CommandContext(), child), Now: time.Now, Environment: child,
			Open: func(ctx context.Context) (Store, store.Identity, error) {
				s, e := store.OpenWithEnvironment(ctx, env)
				if e != nil {
					return nil, store.Identity{}, e
				}
				return s, s.Identity, nil
			}}
	})
	return Run(args, Dependencies{setup: configure}, out, errout)
}

func Run(args []string, d Dependencies, out, errout io.Writer) int {
	f := flag.NewFlagSet("issue-label-projector", flag.ContinueOnError)
	f.SetOutput(errout)
	path := f.String("config", "", "")
	once := f.Bool("once", false, "")
	limit := f.Int("limit", 100, "")
	issue := f.Int("issue", 0, "")
	var requested reposFlag
	f.Var(&requested, "repo", "")
	if e := f.Parse(args); e != nil {
		if e == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if !*once || *path == "" || len(f.Args()) > 0 {
		fmt.Fprintln(errout, "--config and --once are required; schedule repeated bounded passes externally")
		return 2
	}
	if d.setup != nil {
		var ok bool
		if d, ok = d.setup(); !ok {
			return 1
		}
	}
	cli := d.commandContext
	if cli == nil {
		cli = context.Background()
	}
	repos, e := config.LoadContext(cli, *path, d.Environment)
	if e != nil {
		fmt.Fprintln(errout, e)
		return 1
	}
	if len(requested) > 0 {
		outside := []string{}
		for _, r := range requested {
			if !slices.Contains(repos, r) && !slices.Contains(outside, r) {
				outside = append(outside, r)
			}
		}
		if len(outside) > 0 {
			sort.Strings(outside)
			fmt.Fprintln(errout, "--repo must name an enabled configured repository: "+strings.Join(outside, ", "))
			return 2
		}
		repos = []string{}
		for _, r := range requested {
			if !slices.Contains(repos, r) {
				repos = append(repos, r)
			}
		}
	}
	ctx := context.Background()
	s, id, e := d.Open(ctx)
	if e != nil {
		fmt.Fprintf(errout, "projector: %T\n", e)
		return 1
	}
	defer s.Close()
	var filter *int
	f.Visit(func(v *flag.Flag) {
		if v.Name == "issue" {
			filter = issue
		}
	})
	success, failed, e := Once(ctx, s, id, d.GH, d.Now, repos, filter, *limit, errout)
	if e != nil {
		fmt.Fprintln(errout, e)
		return 1
	}
	fmt.Fprintf(errout, "issue-label projector: succeeded=%d failed=%d\n", success, failed)
	return 0
}
