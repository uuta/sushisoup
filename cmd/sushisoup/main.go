package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup"
	"github.com/uuta/sushisoup/internal/agentrun"
	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/escape"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/initcmd"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/monitor"
	"github.com/uuta/sushisoup/internal/pmservice"
	"github.com/uuta/sushisoup/internal/projector"
	"github.com/uuta/sushisoup/internal/prwatcher"
	"github.com/uuta/sushisoup/internal/prwatcher/resolution"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewservice"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/slicer"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/up"
	"github.com/uuta/sushisoup/internal/version"
)

type schemaStore interface {
	Schema(context.Context) (int, bool, error)
	Close()
}

const doctorInvalidEnvironment = "doctor: invalid environment configuration"

func doctor(ctx context.Context, w io.Writer, get func(string) string, missingTools func() []string, open func(context.Context) (schemaStore, error)) int {
	if _, _, e := store.Environment(get); e != nil {
		var identity *store.IdentityError
		if errors.As(e, &identity) {
			// Environment constructs IdentityError reasons from fixed text and key names.
			fmt.Fprintf(w, "doctor: %s\n", identity.Reason)
		} else {
			fmt.Fprintln(w, doctorInvalidEnvironment)
		}
		return 1
	}
	if missing := missingTools(); len(missing) > 0 {
		fmt.Fprintf(w, "doctor: missing required tools: %s\n", strings.Join(missing, ", "))
		return 1
	}
	s, e := open(ctx)
	if e != nil {
		fmt.Fprintln(w, "doctor: database connection failed (check SUSHISOUP_DATABASE_URL and ensure PostgreSQL 17 is running)")
		return 1
	}
	defer s.Close()
	v, dirty, e := s.Schema(ctx)
	if e != nil {
		fmt.Fprintln(w, "doctor: schema check failed (ensure migrations are initialized with 'sushisoup db migrate')")
		return 1
	}
	expected := sushisoup.ExpectedSchemaVersion()
	fmt.Fprintf(w, "schema version=%d dirty=%t expected=%d\n", v, dirty, expected)
	code := 0
	if dirty {
		fmt.Fprintln(w, "doctor: schema is dirty")
		code = 1
	}
	if v != expected {
		fmt.Fprintln(w, "doctor: schema version mismatch (run 'sushisoup db migrate')")
		code = 1
	}
	return code
}

func doctorMissingTools(ctx context.Context, env runtimeenv.Environment) []string {
	var missing []string
	child := env.Child()
	for _, name := range []string{"gh", "herdr"} {
		if runtimeenv.Command(ctx, child, name).Err != nil {
			missing = append(missing, name)
		}
	}
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("/usr/bin/sandbox-exec"); err != nil {
			missing = append(missing, "sandbox-exec")
		}
	case "linux":
		missing = append(missing, reviewprocess.MissingLinuxSandboxTools()...)
	}
	return missing
}

func databaseCommand(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	const help = "usage: sushisoup db {migrate|status}"
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(out, help)
		return 0
	}
	if len(args) != 1 || args[0] != "migrate" && args[0] != "status" {
		fmt.Fprintln(errout, help)
		return 2
	}
	env, err := load()
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if args[0] == "migrate" {
		err = store.Migrate(ctx, env.Get)
	} else {
		var status store.MigrationStatus
		status, err = store.ReadMigrationStatus(ctx, env.Get)
		if err == nil {
			fmt.Fprintf(out, "schema version=%d dirty=%t expected=%d\n", status.Version, status.Dirty, status.Expected)
			err = status.Validate()
		}
	}
	if err != nil {
		fmt.Fprintf(errout, "db %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

const usage = "usage: sushisoup {version|slice|init|herdr-server|up|doctor|db|check-identity|launcher|pr-watcher|issue-label-projector|workflow-monitor|escape-observer|run-evidence|review-service|pm-step-service|engineer-result|mark-pr-open|record-ci-failure-classification|record-review-comment-resolution|base-sync|mark-blocked|run|resume|model-settings|provision-labels}"

func run(args []string, out, errout io.Writer) int {
	return runWithEnvironment(args, runtimeenv.Load, out, errout)
}

func runWithEnvironment(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(errout, usage)
		return 2
	}
	name, args := args[0], args[1:]
	switch name {
	case "--help", "-h":
		fmt.Fprintln(out, usage)
		return 0
	case "slice":
		return slicer.Command(args, load, out, errout)
	case "run-evidence":
		return runEvidence(args, out, errout, runtimeenv.Configure(load, errout, func(env runtimeenv.Environment) openEvidenceStore {
			return func(ctx context.Context) (evidenceStore, error) { return store.OpenWithLookup(ctx, env.Get) }
		}))
	case "base-sync":
		return basesync.Command(args, load, out, errout, func(env runtimeenv.Environment, id string) (basesync.RunIdentity, error) {
			ctx := context.Background()
			db, err := store.OpenWithLookup(ctx, env.Get)
			if err != nil {
				return basesync.RunIdentity{}, err
			}
			defer db.Close()
			run, err := db.ResolveRun(ctx, id, "", 0)
			return basesync.RunIdentity{ID: run.ID, Repo: run.Repo, Branch: run.Branch, Issue: run.Issue, Base: run.Parent, SourceRepository: run.SourceRepository}, err
		})
	case "record-review-comment-resolution":
		return resolution.Command(args, load, func(env runtimeenv.Environment, stderr io.Writer) resolution.GitHub {
			return prwatcher.NewClientWithEnvironment(env, stderr)
		}, out, errout)
	case "engineer-result", "mark-pr-open", "record-ci-failure-classification", "mark-blocked", "resume", "model-settings", "provision-labels":
		return agentrun.Command(name, args, ".", load, out, errout)
	case "version":
		if len(args) != 0 {
			return 2
		}
		fmt.Fprintln(out, version.Commit)
		return 0
	case "init":
		return initcmd.Command(args, out, errout)
	case "herdr-server":
		return herdr.ServerCommand(args, load, out, errout)
	case "up":
		return up.Command(args, load, out, errout)
	case "db":
		return databaseCommand(args, load, out, errout)
	case "doctor":
		if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
			fmt.Fprintln(out, "usage: sushisoup doctor")
			return 0
		}
		if len(args) != 0 {
			return 2
		}
		env, err := load()
		if err != nil {
			fmt.Fprintln(errout, doctorInvalidEnvironment)
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return doctor(ctx, out, env.Get, func() []string { return doctorMissingTools(ctx, env) }, func(c context.Context) (schemaStore, error) {
			return store.OpenWithLookup(c, env.Get)
		})
	case "check-identity":
		return checkIdentity(args, load, out, errout)
	case "pm-step-service":
		return pmservice.Command(args, ".", load, out, errout)
	case "review-service":
		return reviewservice.Command(args, ".", load, out, errout)
	case "run":
		return launcher.RunCommand(args, ".", load, out, errout)
	case "launcher":
		return launcher.Command(args, ".", load, out, errout)
	case "pr-watcher":
		return prwatcher.WatcherCommand(args, load, out, errout)
	case "escape-observer":
		return escape.Command(args, load, out, errout)
	case "workflow-monitor":
		return monitor.Command(args, load, out, errout)
	case "issue-label-projector":
		return projector.Command(args, load, out, errout)
	default:
		fmt.Fprintln(errout, usage)
		return 2
	}
}
func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }
