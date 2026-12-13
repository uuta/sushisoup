package herdr

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func herdrLaunchdJob(parent context.Context, environment []string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	cmd := runtimeenv.Command(ctx, environment, "/bin/launchctl", "print", fmt.Sprintf("gui/%d/local.sushisoup.herdr-server", os.Getuid()))
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return string(out), err
}

func launchdHasPID(output string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if ok && key == "pid" {
			pid, err := strconv.Atoi(value)
			return err == nil && pid > 0
		}
	}
	return false
}

func ValidateServerMode(mode string, present bool) error {
	if !present || mode == "launchd" || mode == "external" {
		return nil
	}
	return reviewprotocol.NewError(reviewprotocol.ClassValueError, "SUSHISOUP_HERDR_SERVER_MODE must be launchd or external")
}

func dedicatedSession(session string, lookup func(string) (string, bool)) (string, error) {
	if session == "" {
		var present bool
		if lookup != nil {
			session, present = lookup("SUSHISOUP_HERDR_SESSION")
		}
		if !present {
			session = "sushisoup"
		}
	}
	if session == "default" || !sessionPattern.MatchString(session) {
		return "", Failure(ClassLegacyIdentity, "configure a dedicated SUSHISOUP_HERDR_SESSION (default sushisoup)", nil)
	}
	return session, nil
}

func (g *Gateway) checkServerOwnership() error {
	var mode string
	var present bool
	if g.Lookup != nil {
		mode, present = g.Lookup("SUSHISOUP_HERDR_SERVER_MODE")
	}
	if err := ValidateServerMode(mode, present); err != nil {
		return err
	}
	if g.Session == "default" || !sessionPattern.MatchString(g.Session) {
		return Failure(ClassLegacyIdentity, "a dedicated named Herdr session is required", nil)
	}
	external := present && mode == "external"
	if !external {
		if g.Launchctl == nil {
			return nil
		}
		out, err := g.Launchctl()
		if err == nil && launchdHasPID(out) {
			return nil
		}
	}
	// A missing/unloaded job also has no PID. Never expose launchctl output or
	// errors: the job's environment may contain credentials.
	status, err := g.Call([]string{"status", "server", "--json"}, 0)
	if err != nil {
		return err
	}
	running, ok := status.Get("running").(bool)
	if !ok {
		return Failure(ClassMalformedJSON, "Herdr server status has no running boolean", nil)
	}
	if external {
		if !running {
			return Failure(ClassServerAbsent, "dedicated Herdr server is stopped; run sushisoup herdr-server", nil)
		}
		return nil
	}
	if !running {
		return nil
	}
	failure := Failure(ClassReplacedAgent, "sushisoup の Herdr サーバーが launchd のジョブで動いていない。`herdr --session \"$SUSHISOUP_HERDR_SESSION\" server stop` で止めると launchd が正しいサーバーを起動する", nil)
	failure.Code = string(CodeUnmanagedServer)
	return failure
}

// ServerCommand replaces sushisoup with Herdr so launchd owns the server PID and
// signals reach it directly.
func ServerCommand(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	const usage = "usage: sushisoup herdr-server"
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, usage)
		return 0
	}
	if len(args) != 0 {
		fmt.Fprintln(errout, usage)
		return 2
	}
	env, err := load()
	if err == nil {
		err = startServer(env, syscall.Exec)
	}
	fmt.Fprintf(errout, "herdr-server: %v\n", err)
	return 1
}

func startServer(env runtimeenv.Environment, replace func(string, []string, []string) error) error {
	session, err := dedicatedSession("", env.Lookup)
	if err != nil {
		return err
	}
	home, err := env.Home()
	if err != nil {
		return err
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return err
	}
	defaultPath := filepath.Join(home, ".config/sushisoup/herdr.toml")
	path := env.Get("HERDR_CONFIG_PATH")
	if path == "" {
		path = defaultPath
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	if path == defaultPath {
		dir, err := pathutil.OpenTrustedDirectory(home, ".config/sushisoup")
		if err != nil {
			return fmt.Errorf("HERDR_CONFIG_PATH: %w", err)
		}
		err = pathutil.CheckTrustedFile(dir, "herdr.toml")
		dir.Close()
		if err != nil {
			return fmt.Errorf("HERDR_CONFIG_PATH: %w", err)
		}
	} else if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("HERDR_CONFIG_PATH must point to an existing regular file")
	}
	// Only forward named runtime inputs. Custom monitor webhook keys need
	// not follow any naming convention or live in the default config.
	child := slices.DeleteFunc(env.Child(), func(entry string) bool {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "HERDR_CONFIG_PATH", "SUSHISOUP_HERDR_SESSION":
			return true
		case "HOME", runtimeenv.FileKey:
			return false
		case "USER", "LOGNAME", "SHELL", "TERM", "LANG", "LC_ALL", "SSH_AUTH_SOCK", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "XDG_CACHE_HOME":
			return strings.Contains(value, "://")
		default:
			return !runtimeenv.IsChildFileKey(key)
		}
	})
	child = append(child, "HERDR_CONFIG_PATH="+path, "SUSHISOUP_HERDR_SESSION="+session)
	cmd := runtimeenv.Command(context.Background(), child, "herdr", "--session", session, "server")
	if cmd.Err != nil {
		return cmd.Err
	}
	return replace(cmd.Path, cmd.Args, child)
}
