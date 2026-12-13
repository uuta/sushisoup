package escape

import (
	"context"
	"flag"
	"fmt"
	"io"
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
	Open           func(context.Context) (Store, error)
	GH             GitHub
	Now            func() time.Time
}

func Command(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	configure := runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) Dependencies {
		child := env.Child()
		return Dependencies{commandContext: env.CommandContext(), Open: func(ctx context.Context) (Store, error) {
			return store.OpenWithEnvironment(ctx, env)
		}, GH: gh.WithContext(env.CommandContext(), child), Now: time.Now, Environment: child}
	})
	return Run(args, Dependencies{setup: configure}, out, errout)
}

func Run(args []string, d Dependencies, out, errout io.Writer) int {
	f := flag.NewFlagSet("escape-observer", flag.ContinueOnError)
	f.SetOutput(errout)
	path := f.String("config", "", "")
	once := f.Bool("once", false, "")
	if err := f.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if !*once || *path == "" || len(f.Args()) != 0 {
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
	repos, err := config.LoadContext(cli, *path, d.Environment)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	ctx := context.Background()
	s, err := d.Open(ctx)
	if err != nil {
		fmt.Fprintf(errout, "escape observer: failed (%T)\n", err)
		return 1
	}
	defer s.Close()
	if err = Once(ctx, s, d.GH, repos, d.Now, errout); err != nil {
		fmt.Fprintf(errout, "escape observer: failed (%T)\n", err)
		return 1
	}
	return 0
}
