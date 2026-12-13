package monitor

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

type Dependencies struct {
	commandContext  context.Context
	setup           func() (Dependencies, bool)
	environment     *runtimeenv.Environment
	Lookup          func(string) string
	Open            func(context.Context) (Store, error)
	Post            func(string, string) *slack.DeliveryError
	LaunchdFailures func(context.Context) []string
}

func Command(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	configure := runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) Dependencies {
		return Dependencies{commandContext: env.CommandContext(), Lookup: env.Get, Post: slack.Post, environment: &env,
			Open: func(ctx context.Context) (Store, error) { return store.OpenWithEnvironment(ctx, env) }}
	})
	return Run(args, Dependencies{setup: configure}, out, errout)
}

func Run(args []string, d Dependencies, out, errout io.Writer) int {
	f := flag.NewFlagSet("workflow-monitor", flag.ContinueOnError)
	f.SetOutput(errout)
	path := f.String("config", "", "")
	once := f.Bool("once", false, "")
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
	var child []string
	probe := d.LaunchdFailures
	if d.environment != nil {
		child = d.environment.Child()
		probe = func(ctx context.Context) []string { return launchdFailures(ctx, child) }
	}
	cli := d.commandContext
	if cli == nil {
		cli = context.Background()
	}
	c, e := config.LoadWorkflowMonitorContext(cli, *path, child)
	if e != nil {
		fmt.Fprintln(errout, e)
		return 1
	}
	if !c.Enabled {
		fmt.Fprintln(errout, "workflow monitor: disabled")
		return 0
	}
	webhook := strings.TrimSpace(d.Lookup(c.SlackWebhookEnv))
	if webhook == "" {
		fmt.Fprintf(errout, "workflow monitor Slack destination env %s is unset\n", c.SlackWebhookEnv)
		return 2
	}
	repos, e := config.LoadContext(cli, *path, child)
	if e != nil {
		fmt.Fprintln(errout, e)
		return 1
	}
	ctx := context.Background()
	if probe != nil {
		for _, label := range probe(cli) {
			message := fmt.Sprintf("sushisoup workflow monitor: %s last exit code = 78: EX_CONFIG; launchd refused startup; inspect launchctl print and re-register the plist with bootout/bootstrap", label)
			fmt.Fprintln(errout, message)
			if failure := d.Post(webhook, message); failure != nil {
				fmt.Fprintf(errout, "workflow monitor: launchd alert failed (%s)\n", failure.Name)
			}
		}
	}
	s, e := d.Open(ctx)
	if e != nil {
		fmt.Fprintf(errout, "workflow monitor: failed (%T)\n", e)
		return 2
	}
	defer s.Close()
	outcome, e := Once(ctx, s, repos, c.Thresholds, webhook, d.Post, errout)
	if e != nil {
		fmt.Fprintf(errout, "workflow monitor: failed (%T)\n", e)
		return 2
	}
	fmt.Fprintf(errout, "workflow monitor: %s\n", outcome)
	return 0
}
