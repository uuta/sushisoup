package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

func checkIdentity(args []string, load runtimeenv.Loader, out, stderr io.Writer) int {
	flags := flag.NewFlagSet("check-identity", flag.ContinueOnError)
	flags.SetOutput(stderr)
	const usage = "usage: sushisoup check-identity --runner ID --machine ID"
	flags.Usage = func() {}
	var expected store.Identity
	for name, target := range map[string]*string{"runner": &expected.Runner, "machine": &expected.Machine} {
		flags.Func(name, "expected "+name+" ID", func(value string) error {
			if strings.TrimSpace(value) == "" {
				return errors.New("expected a non-empty ID")
			}
			*target = value
			return nil
		})
	}
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Fprintln(out, usage)
			return 0
		}
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if expected.Runner == "" || expected.Machine == "" || flags.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	env, err := load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	_, actual, err := store.Environment(env.Get)
	if err != nil {
		fmt.Fprintf(stderr, "check-identity: %s\n", err)
		return 1
	}
	if actual != expected {
		fmt.Fprintln(stderr, "check-identity: configured runner or machine ID differs from the expected identity")
		return 1
	}
	return 0
}
