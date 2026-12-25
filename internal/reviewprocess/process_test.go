package reviewprocess

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyshlex"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"golang.org/x/sys/unix"
)

func cleanStream() string {
	return fmt.Sprintf("{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":%q}}\n{\"type\":\"turn.completed\"}\n", clean)
}

const clean = `{"status":"clean","must_fix":[],"optional":[],"verification":[],"summary":"clean","blocker_kind":null}`

func TestReviewerExecutableRequiresAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	name := "reviewer-fixture"
	if err := os.WriteFile(name, nil, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ program, search string }{
		{name, "."},
		{"./" + name, dir},
	} {
		path, err := lookupProgram(tc.program, reviewSearchPath(tc.search))
		require.Empty(t, path)
		require.Error(t, err)
	}
	path, err := lookupProgram(name, reviewSearchPath(dir))
	if want := filepath.Join(dir, name); path != want || err != nil {
		t.Fatalf("lookupProgram(%q) = %q, %v, want %q", name, path, err, want)
	}
}

func TestReviewerPassesAbsoluteSearchPathToLauncher(t *testing.T) {
	o := modelOptions(t, "clean")
	launcher := filepath.Join(t.TempDir(), "launcher")
	bin := t.TempDir()
	helper := filepath.Join(bin, "fixture-helper")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nexec \"$@\"\n"), 0700))
	require.NoError(t, os.WriteFile(launcher, []byte("#!/bin/sh\n[ \"$PATH\" = \""+
		bin+"\" ] || exit 90\nexec fixture-helper \"$@\"\n"), 0700))
	o.Argv = append([]string{launcher}, o.Argv...)
	lookup := o.LookupEnv
	o.LookupEnv = func(key string) (string, bool) {
		if key == "PATH" {
			return "relative::.:" + bin + ":", true
		}
		return lookup(key)
	}
	_, err := new(Runner).Run(o)
	require.NoError(t, err)
}

func TestSandboxedProvidersUseResolvedExecutable(t *testing.T) {
	requireReviewSandbox(t, runtime.GOOS)
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			bin := t.TempDir()
			provider := filepath.Join(bin, engine)
			script := "#!/bin/sh\n[ \"$0\" = \"" + provider + "\" ] && [ \"$PATH\" = \"" + bin + "\" ] || exit 91\nexec \"$@\"\n"
			require.NoError(t, os.WriteFile(provider, []byte(script), 0700))
			o.Argv = append([]string{engine}, o.Argv...)
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				if key == "PATH" {
					return ".:" + bin + ":relative", true
				}
				return lookup(key)
			}
			_, err := new(Runner).Run(o)
			require.NoError(t, err)
		})
	}
}

// Helper subprocesses receive only the runner's explicit environment. Their
// programs are this test executable, never the installed model CLIs.
func TestProcessHelper(t *testing.T) {
	marker := -1
	for i, arg := range os.Args {
		if arg == "--review-helper" {
			marker = i
			break
		}
	}
	if marker < 0 {
		return
	}
	mode := os.Args[marker+1]
	terminal := func() { fmt.Print(cleanStream()) }
	switch mode {
	case "clean", "output-exact", "output-plus-one":
		_, _ = os.ReadFile("/dev/stdin")
		terminal()
		if mode == "output-plus-one" {
			fmt.Fprint(os.Stderr, "e")
		}
	case "opencode":
		prompt, err := os.ReadFile("/dev/stdin")
		if err != nil || len(prompt) == 0 || os.Getenv("OPENCODE_DISABLE_PROJECT_CONFIG") != "1" {
			os.Exit(9)
		}
		config, err := os.ReadFile(os.Getenv("OPENCODE_CONFIG"))
		if err != nil || string(config) != opencodeReviewConfig || filepath.Dir(os.Getenv("OPENCODE_CONFIG")) != os.Getenv("TMPDIR") {
			os.Exit(10)
		}
		fmt.Print(opencodeStream())
	case "claude":
		_, _ = os.ReadFile("/dev/stdin")
		fmt.Printf("{\"type\":\"result\",\"is_error\":false,\"subtype\":\"success\",\"structured_output\":%s}\n", clean)
	case "epipe":
		os.Stdin.Close()
		terminal()
	case "malformed":
		fmt.Print("[]\n")
	case "utf8":
		_, _ = os.Stdout.Write([]byte{'"', 255, '"', '\n'})
	case "truncated":
		fmt.Print(`{"type":"turn.completed"}`)
	case "provider":
		fmt.Print("{\"type\":\"turn.failed\"}\n{\"type\":\"turn.completed\"}\n")
	case "duplicate":
		terminal()
		fmt.Print("{\"type\":\"turn.completed\"}\n")
	case "missing":
		fmt.Print("{\"type\":\"other\"}\n")
	case "nonzero":
		os.Exit(7)
	case "stderr-limit":
		fmt.Fprint(os.Stderr, strings.Repeat("e", 65536))
	case "both-limit":
		fmt.Print(strings.Repeat(" ", 32768))
		fmt.Fprint(os.Stderr, strings.Repeat("e", 32768))
	case "event-limit":
		fmt.Print(strings.Repeat("x", 3*1024*1024))
	case "sleep":
		time.Sleep(250 * time.Millisecond)
	case "sandbox-descendant":
		conn, err := net.Dial("tcp", os.Args[marker+2])
		sandboxCheck(err)
		_, _ = io.Copy(io.Discard, conn)
		conn.Close()
	case "sandbox-parent":
		child := exec.Command(os.Args[0], "-test.run=^TestProcessHelper$", "--", "--review-helper", "sandbox-descendant", os.Args[marker+2])
		child.Stdin = os.Stdin
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		sandboxCheck(child.Run())
	case "held-pipe", "descendants":
		child := exec.Command(os.Args[0], "-test.run=^TestProcessHelper$", "--", "--review-helper", "sleep")
		child.Env = []string{}
		if mode == "held-pipe" {
			child.Stdout = os.Stdout
		}
		if err := child.Start(); err != nil {
			os.Exit(9)
		}
		terminal()
	case "ignore-term":
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		fmt.Print("{\"type\":\"ready\"}\n")
		for {
			time.Sleep(time.Second)
		}
	case "environment":
		selected, set := os.LookupEnv(runtimeenv.FileKey)
		env, err := runtimeenv.Load()
		if !set || selected != "" || err != nil || env.Get("SECRET_FROM_DEFAULT_FILE") != "" {
			os.Exit(11)
		}
		for _, entry := range os.Environ() {
			name, _, _ := strings.Cut(entry, "=")
			if name == "CONTRACT_SECRET_CANARY" || name == "SUSHISOUP_DATABASE_URL" || name == "SUSHISOUP_SLACK_WEBHOOK_URL" {
				os.Exit(9)
			}
		}
		terminal()
	}
	os.Exit(0)
}

func modelOptions(t *testing.T, mode string) Options {
	t.Helper()
	root := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"HOME": root, "TMPDIR": root, "PATH": root, "LANG": "en_US.UTF-8", "CONTRACT_SECRET_CANARY": "dummy", "SUSHISOUP_DATABASE_URL": "dummy", "SUSHISOUP_SLACK_WEBHOOK_URL": "dummy"}
	if mode == "environment" {
		directory := filepath.Join(root, ".config/sushisoup")
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(directory, "env")
		if err := os.WriteFile(path, []byte("SECRET_FROM_DEFAULT_FILE=fixture-secret\n"), 0600); err != nil {
			t.Fatal(err)
		}
		values[runtimeenv.FileKey] = path
	}
	return Options{Argv: []string{binary, "-test.run=^TestProcessHelper$", "--", "--review-helper", mode}, Prompt: strings.Repeat("input", 100000), Engine: "codex", Worktree: root, LogDir: filepath.Join(root, "logs"), Deadline: time.Now().Add(5 * time.Second), LookupEnv: func(key string) (string, bool) { v, ok := values[key]; return v, ok }, Grace: 40 * time.Millisecond}
}

func requireReviewSandbox(t *testing.T, platform string) {
	t.Helper()
	if runtime.GOOS != platform {
		t.Skipf("requires %s", platform)
	}
	switch platform {
	case "darwin":
		if err := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run(); err != nil {
			t.Skipf("sandbox-exec unavailable: %v", err)
		}
	case "linux":
		path := systemBubblewrap()
		unshare := systemUnshare()
		if path == "" || unshare == "" {
			t.Skip("system bubblewrap or unshare unavailable")
		}
		argv := privateMountArgv(unshare, []string{path, "--unshare-user", "--disable-userns", "--unshare-pid", "--die-with-parent", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--chdir", "/", "--", "/bin/true"})
		if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
			t.Skipf("bubblewrap namespaces unavailable: %v: %s", err, out)
		}
	default:
		t.Skip("requires Darwin or Linux")
	}
}

func sandboxModelOptions(t *testing.T, engine string) Options {
	t.Helper()
	o := modelOptions(t, engine)
	o.Engine = engine
	// Go's test binary may live under the host /tmp, which bwrap masks.
	binary := filepath.Join(o.Worktree, "model-fixture")
	if err := os.Link(o.Argv[0], binary); err != nil {
		src, err := os.Open(o.Argv[0])
		require.NoError(t, err)
		defer src.Close()
		dst, err := os.OpenFile(binary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
		require.NoError(t, err)
		_, err = io.Copy(dst, src)
		require.NoError(t, dst.Close())
		require.NoError(t, err)
	}
	o.Argv[0] = binary
	home := t.TempDir()
	lookup := o.LookupEnv
	o.LookupEnv = func(key string) (string, bool) {
		if key == "HOME" {
			return home, true
		}
		return lookup(key)
	}
	if engine == "opencode" {
		for _, dir := range opencodeDirectories(home) {
			require.NoError(t, os.MkdirAll(dir, 0700))
		}
	}
	return o
}

func sandboxCheck(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func TestLinuxBubblewrapIsolation(t *testing.T) {
	requireReviewSandbox(t, "linux")
	testReviewSandboxIsolation(t)
	t.Run("linked_metadata_access", testBubblewrapGitAccess)
	t.Run("launch_write_access", testBubblewrapLaunchAccess)
	t.Run("private_scratch", testBubblewrapPrivateScratch)
	t.Run("claude_config", testBubblewrapClaudeConfig)
	t.Run("opencode_ignores_claude_config", testBubblewrapOpencodeIgnoresClaudeConfig)
	t.Run("tmp_root_aliases", testBubblewrapTmpRootAliases)
	t.Run("pinned_read_only_source", testBubblewrapPinnedReadOnlySource)
	t.Run("claude_config_access", testBubblewrapClaudeConfigAccess)
	t.Run("launch_tmp_identity", testBubblewrapLaunchTmpIdentity)
	t.Run("moved_launch_masks", testBubblewrapMovedLaunchMasks)
	t.Run("masks_after_approval", testBubblewrapMasksAfterApproval)
	t.Run("relative_home", testBubblewrapRelativeHome)
	t.Run("symlink_parent_home", testBubblewrapSymlinkParentHome)
	t.Run("opencode_write_path_authorization", testBubblewrapOpencodeWritePathAuthorization)
	t.Run("live_deleted_suffix", testBubblewrapLiveDeletedSuffix)
	t.Run("scratch_under_opencode_cache", testBubblewrapScratchUnderOpencodeCache)
	t.Run("host_scratch_name_collision", testBubblewrapScratchNameCollision)
	t.Run("runtime_environment_masks", testBubblewrapRuntimeEnvironmentMasks)
	t.Run("loaded_runtime_environment", testBubblewrapLoadedRuntimeEnvironment)
	t.Run("child_only_mount", testBubblewrapChildOnlyMount)
	t.Run("child_only_git_ancestor", testBubblewrapChildOnlyGitAncestor)
	if root := os.Getenv("SUSHISOUP_TEST_SHARED_MOUNT_ROOT"); root != "" {
		t.Run("shared_mount_propagation", func(t *testing.T) {
			testBubblewrapSharedMountPropagation(t, root)
		})
		t.Run("opencode_host_submount", func(t *testing.T) {
			testBubblewrapOpencodeHostSubmount(t, root)
		})
		t.Run("opencode_git_common_bind", func(t *testing.T) {
			testBubblewrapOpencodeGitBind(t, root, "opencode-common-home", ".", ".")
		})
		t.Run("opencode_git_submount_bind", func(t *testing.T) {
			testBubblewrapOpencodeGitBind(t, root, "opencode-git-submount-home", "objects", "objects")
		})
		t.Run("inherited_host_tmp", func(t *testing.T) {
			testBubblewrapInheritedHostTmp(t, root)
		})
	}
	if root := os.Getenv("SUSHISOUP_TEST_ENV_BIND_ROOT"); root != "" {
		t.Run("inherited_runtime_environment", func(t *testing.T) {
			testBubblewrapInheritedRuntimeEnvironment(t, root, os.Getenv("SUSHISOUP_TEST_ENV_BIND_INNER"))
		})
	}
	t.Run("renamed_runtime_environment", testBubblewrapRenamedRuntimeEnvironment)
	t.Run("runtime_environment_appears_at_launch", testBubblewrapRuntimeEnvironmentAppears)
	t.Run("runtime_environment_appears_at_approval", testBubblewrapRuntimeEnvironmentAppearsAtApproval)
}

func TestDarwinReviewSandboxIsolation(t *testing.T) {
	requireReviewSandbox(t, "darwin")
	testReviewSandboxIsolation(t)
}

func testReviewSandboxIsolation(t *testing.T) {
	t.Helper()
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			parent, bin := t.TempDir(), t.TempDir()
			worktree := filepath.Join(t.TempDir(), "linked")
			gitPath := "/usr/bin/git"
			if runtime.GOOS == "darwin" {
				// Avoid the Xcode launcher, which tries to write a host cache.
				out, err := exec.Command("/usr/bin/xcrun", "--find", "git").Output()
				require.NoError(t, err)
				gitPath = strings.TrimSpace(string(out))
			}
			git := func(dir string, args ...string) string {
				t.Helper()
				cmd := exec.Command(gitPath, args...)
				cmd.Dir = dir
				cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + parent}
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", out)
				return strings.TrimSpace(string(out))
			}
			git(parent, "init", "-q")
			require.NoError(t, os.WriteFile(filepath.Join(parent, "tracked"), []byte("original\n"), 0600))
			git(parent, "add", "tracked")
			git(parent, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "fixture")
			git(parent, "worktree", "add", "--detach", worktree, "HEAD")
			binary := filepath.Join(worktree, filepath.Base(o.Argv[0]))
			require.NoError(t, os.Rename(o.Argv[0], binary))
			o.Argv[0] = binary
			o.Worktree, o.LogDir = worktree, filepath.Join(worktree, "logs")
			require.NoError(t, os.WriteFile(filepath.Join(worktree, "tracked"), []byte("changed\n"), 0600))
			gitFile := filepath.Join(worktree, ".git")
			gitFileBefore, err := os.ReadFile(gitFile)
			require.NoError(t, err)
			gitDir := git(worktree, "rev-parse", "--absolute-git-dir")
			common := git(worktree, "rev-parse", "--path-format=absolute", "--git-common-dir")
			home, _ := o.LookupEnv("HOME")

			hostTmp, err := os.CreateTemp("/tmp", "sushisoup-host-tmp-")
			require.NoError(t, err)
			t.Cleanup(func() { os.Remove(hostTmp.Name()) })
			_, err = hostTmp.WriteString("host")
			require.NoError(t, err)
			require.NoError(t, hostTmp.Close())

			lookup := o.LookupEnv
			unusable := filepath.Join(bin, "not-a-directory")
			require.NoError(t, os.WriteFile(unusable, nil, 0600))
			search := []string{unusable, bin, filepath.Dir(gitPath), "/usr/bin", "/bin"}
			if runtime.GOOS == "linux" {
				blocked := filepath.Join(t.TempDir(), "blocked")
				require.NoError(t, os.Mkdir(blocked, 0000))
				loop := filepath.Join(bin, "loop")
				require.NoError(t, os.Symlink("loop", loop))
				search = append([]string{filepath.Join(blocked, "inaccessible"), loop}, search...)
			}
			o.LookupEnv = func(key string) (string, bool) {
				if key == "PATH" {
					return strings.Join(search, ":"), true
				}
				return lookup(key)
			}
			require.NoError(t, os.WriteFile(filepath.Join(bin, "review-fixture-path"), []byte("#!/bin/sh\nexit 0\n"), 0700))
			script := filepath.Join(bin, "check-sandbox")
			const check = `#!/bin/sh
set -eux
platform=$1 engine=$2 host_tmp=$3 git_dir=$4 common=$5
shift 5
review-fixture-path
for target in "$PWD/.git" "$git_dir/HEAD" "$common/config"; do
  [ -r "$target" ]
done
# The existing Darwin opencode profile denies Git's open("/dev/null", O_RDWR).
if [ "$platform" = linux ] || [ "$engine" = claude ]; then
  [ "$(git status --short --untracked-files=no)" = " M tracked" ]
  case "$(git diff -- tracked)" in *"+changed"*) ;; *) exit 20 ;; esac
  [ "$(git log -1 --format=%s)" = fixture ]
  [ "$(git show HEAD:tracked)" = original ]
  if git config --local fixture.denied true 2>"$TMPDIR/check-errors"; then exit 22; fi
fi
for target in "$PWD/denied" "$PWD/.git" "$git_dir/denied" "$common/denied" "$HOME/denied"; do
  if (printf unexpected >> "$target") 2>"$TMPDIR/check-errors"; then exit 21; fi
done
printf allowed > "$TMPDIR/allowed"
if [ "$engine" = opencode ]; then
  for dir in .local/share/opencode .local/state/opencode .cache/opencode; do
    printf allowed > "$HOME/$dir/allowed"
  done
fi
if [ "$platform" = linux ]; then
  [ ! -e "$host_tmp" ]
  printf private > "$host_tmp"
  mkdir "/tmp/claude-$(id -u)"
else
  if (printf unexpected >> "$host_tmp") 2>"$TMPDIR/check-errors"; then exit 23; fi
fi
exec "$@"
`
			require.NoError(t, os.WriteFile(script, []byte(check), 0700))
			o.Argv = append([]string{filepath.Base(script), runtime.GOOS, engine, hostTmp.Name(), gitDir, common}, o.Argv...)
			o.Deadline = time.Now().Add(10 * time.Second)
			_, err = new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
			for _, dir := range []string{worktree, home, gitDir, common} {
				require.NoFileExists(t, filepath.Join(dir, "denied"))
			}
			checkContent := func(path, want string) {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, string(data))
			}
			checkContent(gitFile, string(gitFileBefore))
			checkContent(hostTmp.Name(), "host")
			if engine == "opencode" {
				for _, dir := range opencodeDirectories(home) {
					checkContent(filepath.Join(dir, "allowed"), "allowed")
				}
			}
		})
	}
}

func testBubblewrapGitAccess(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			gitDir, common := t.TempDir(), t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte(common+"\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/fixture\n"), 0600))
			require.NoError(t, os.Mkdir(filepath.Join(common, "objects"), 0700))
			require.NoError(t, os.Chmod(common, 0600))
			t.Cleanup(func() { _ = os.Chmod(common, 0700) })

			o.OnStarted = func(int, int) error {
				t.Error("provider started with inaccessible Git metadata")
				return errors.New("unexpected startup")
			}
			_, err := new(Runner).Run(o)
			require.Equal(t, engine+"_read_only_sandbox_unavailable", codeOf(err))
		})
	}
}

func testBubblewrapLaunchAccess(t *testing.T) {
	o := sandboxModelOptions(t, "opencode")
	home, _ := o.LookupEnv("HOME")
	data := opencodeDirectories(home)[0]
	wrapper, marker := bubblewrapBetweenStarts(t, "chmod 500 "+pyshlex.Quote(data))
	o.OnStarted = func(int, int) error {
		t.Error("provider started after losing access to a writable mount")
		return errors.New("unexpected startup")
	}
	_, err := new(Runner).run(o, "linux", func() string { return wrapper })
	require.FileExists(t, marker)
	require.Equal(t, "opencode_read_only_sandbox_unavailable", codeOf(err))
}

const checkPrivateScratch = `
case "$TMPDIR" in /tmp/sushisoup-"$engine"-*) ;; *) exit 20 ;; esac
[ "${TMPDIR%/*}" = /tmp ] && [ "$(/usr/bin/stat -c %a "$TMPDIR")" = 700 ] || exit 21
printf private > "$TMPDIR/allowed" || exit 22
`

func testBubblewrapPrivateScratch(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		for _, layout := range []string{"unset", "missing", "search_write_only"} {
			t.Run(engine+"/"+layout, func(t *testing.T) {
				o := sandboxModelOptions(t, engine)
				parent := ""
				if layout != "unset" {
					parent = filepath.Join(t.TempDir(), "host-temp")
				}
				if layout == "search_write_only" {
					require.NoError(t, os.Mkdir(parent, 0700))
					require.NoError(t, os.WriteFile(filepath.Join(parent, "existing"), []byte("host"), 0600))
					require.NoError(t, os.Symlink("existing", filepath.Join(parent, "link")))
					require.NoError(t, os.Chmod(parent, 0300))
					t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
				}
				setModelTempParent(&o, parent)
				model := filepath.Join(o.Worktree, "check-scratch")
				script := `#!/bin/sh
engine=$1 parent=$2
shift 2
` + checkPrivateScratch + `
case "$parent" in
  /tmp/*) [ ! -e "$parent/existing" ] && [ ! -L "$parent/link" ] || exit 23 ;;
esac
exec "$@"
`
				require.NoError(t, os.WriteFile(model, []byte(script), 0700))
				o.Argv = append([]string{model, engine, parent}, o.Argv...)
				_, err := new(Runner).Run(o)
				stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
				require.NoError(t, err, "%s", stderr)
				switch layout {
				case "missing":
					_, err := os.Lstat(parent)
					require.ErrorIs(t, err, os.ErrNotExist)
				case "search_write_only":
					require.NoError(t, os.Chmod(parent, 0700))
					entries, err := os.ReadDir(parent)
					require.NoError(t, err)
					require.Len(t, entries, 2)
					data, err := os.ReadFile(filepath.Join(parent, "existing"))
					require.NoError(t, err)
					require.Equal(t, "host", string(data))
				}
			})
		}
	}
}

func testBubblewrapClaudeConfig(t *testing.T) {
	for _, layout := range []string{"absolute", "relative", "missing"} {
		t.Run(layout, func(t *testing.T) {
			o := sandboxModelOptions(t, "claude")
			parent := t.TempDir()
			config := filepath.Join(parent, "claude-config")
			if layout != "missing" {
				require.NoError(t, os.Mkdir(config, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(config, "settings.json"), []byte("{}"), 0600))
			}
			setModelTempParent(&o, parent)
			configEnv := config
			if layout == "relative" {
				var err error
				configEnv, err = filepath.Rel(o.Worktree, config)
				require.NoError(t, err)
			}
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				if key == "CLAUDE_CONFIG_DIR" {
					return configEnv, true
				}
				return lookup(key)
			}
			model := filepath.Join(o.Worktree, "check-config")
			script := `#!/bin/sh
engine=claude
` + checkPrivateScratch + `
[ "$(/bin/cat "$CLAUDE_CONFIG_DIR/settings.json")" = '{}' ] || exit 23
if (printf unexpected > "$CLAUDE_CONFIG_DIR/denied") 2>/dev/null; then exit 24; fi
exec "$@"
`
			if layout == "missing" {
				script = `#!/bin/sh
case "$CLAUDE_CONFIG_DIR" in /tmp/sushisoup-claude-*/absent) ;; *) exit 23 ;; esac
[ ! -e "$CLAUDE_CONFIG_DIR" ] || exit 24
if /bin/mkdir "$CLAUDE_CONFIG_DIR" 2>/dev/null; then exit 25; fi
exec "$@"
`
			}
			require.NoError(t, os.WriteFile(model, []byte(script), 0700))
			o.Argv = append([]string{model}, o.Argv...)
			_, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
			require.NoFileExists(t, filepath.Join(config, "denied"))
			if layout == "missing" {
				require.NoDirExists(t, config)
			}
		})
	}
}

func testBubblewrapOpencodeIgnoresClaudeConfig(t *testing.T) {
	o := sandboxModelOptions(t, "opencode")
	config, err := os.MkdirTemp("/tmp", "sushisoup-test-claude-config-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(config) })
	require.NoError(t, os.WriteFile(filepath.Join(config, "settings.json"), []byte("{}"), 0600))
	lookup := o.LookupEnv
	o.LookupEnv = func(key string) (string, bool) {
		if key == "CLAUDE_CONFIG_DIR" {
			return config, true
		}
		return lookup(key)
	}
	model := filepath.Join(o.Worktree, "check-config")
	script := `#!/bin/sh
[ ! -e "$1/settings.json" ] || exit 24
shift
exec "$@"
`
	require.NoError(t, os.WriteFile(model, []byte(script), 0700))
	o.Argv = append([]string{model, config}, o.Argv...)
	_, err = new(Runner).Run(o)
	stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
	require.NoError(t, err, "%s", stderr)
}

func testBubblewrapTmpRootAliases(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "sushisoup-test-root-alias-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	alias := filepath.Join(root, "tmp-alias")
	require.NoError(t, os.Symlink("/tmp", alias))

	aliases := map[string]string{"symlink": alias}
	// An external mount-namespace fixture can supply a real bind alias to
	// exercise matching device/inode values under different canonical paths.
	for kind, name := range map[string]string{
		"bind_mount":         "SUSHISOUP_TEST_HOST_TMP_BIND_ALIAS",
		"outside_bind_mount": "SUSHISOUP_TEST_HOST_TMP_OUTSIDE_BIND_ALIAS",
	} {
		if bound, ok := os.LookupEnv(name); ok {
			aliases[kind] = bound
		}
	}
	for kind, path := range aliases {
		keys := []string{"CLAUDE_CONFIG_DIR", "HOME", "PATH"}
		if kind != "symlink" {
			keys = append(keys, "Worktree")
		}
		for _, key := range keys {
			t.Run(kind+"/"+key, func(t *testing.T) {
				o := sandboxModelOptions(t, "claude")
				if key == "Worktree" {
					o.Worktree = path
					o.LogDir = filepath.Join(path, filepath.Base(root), kind)
				}
				lookup := o.LookupEnv
				o.LookupEnv = func(name string) (string, bool) {
					if name == key {
						return path, true
					}
					return lookup(name)
				}
				o.OnStarted = func(int, int) error {
					t.Error("provider started with an alias to host /tmp")
					return errors.New("unexpected startup")
				}
				_, err := new(Runner).Run(o)
				require.Equal(t, "claude_read_only_sandbox_unavailable", codeOf(err))
			})
		}
	}
}

func testBubblewrapPinnedReadOnlySource(t *testing.T) {
	o := sandboxModelOptions(t, "claude")
	parent, err := os.MkdirTemp("/tmp", "sushisoup-test-pinned-source-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	config := filepath.Join(parent, "config")
	require.NoError(t, os.Mkdir(config, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(config, "settings.json"), []byte("{}"), 0600))
	canary := filepath.Join(filepath.Base(parent), "host-canary")
	require.NoError(t, os.WriteFile(filepath.Join("/tmp", canary), []byte("host-only"), 0600))
	lookup := o.LookupEnv
	o.LookupEnv = func(key string) (string, bool) {
		if key == "CLAUDE_CONFIG_DIR" {
			return config, true
		}
		return lookup(key)
	}
	approved := filepath.Join(o.Worktree, "approved")
	alias, hasAlias := os.LookupEnv("SUSHISOUP_TEST_HOST_TMP_OUTSIDE_BIND_ALIAS")
	if !hasAlias {
		alias = "/tmp"
	}
	script := `#!/bin/sh
while [ ! -e "$1" ]; do /bin/sleep 0.01; done
case "$CLAUDE_CONFIG_DIR" in /tmp/sushisoup-*-claude-config) ;; *) exit 23 ;; esac
[ ! -e "$2/$3" ] || exit 24
[ "$(/bin/cat "$CLAUDE_CONFIG_DIR/settings.json")" = '{}' ] || exit 25
shift 3
exec "$@"
`
	model := filepath.Join(o.Worktree, "check-pinned-config")
	require.NoError(t, os.WriteFile(model, []byte(script), 0700))
	o.Argv = append([]string{model, approved, alias, canary}, o.Argv...)
	o.OnStarted = func(int, int) error {
		if err := os.Rename(config, config+"-original"); err != nil {
			return err
		}
		if err := os.Symlink(alias, config); err != nil {
			return err
		}
		return os.WriteFile(approved, nil, 0600)
	}
	_, err = new(Runner).Run(o)
	stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
	require.NoError(t, err, "%s", stderr)
}

func testBubblewrapClaudeConfigAccess(t *testing.T) {
	for _, phase := range []string{"preflight", "launch"} {
		t.Run(phase, func(t *testing.T) {
			o := sandboxModelOptions(t, "claude")
			config := t.TempDir()
			t.Cleanup(func() { _ = os.Chmod(config, 0700) })
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				if key == "CLAUDE_CONFIG_DIR" {
					return config, true
				}
				return lookup(key)
			}
			o.OnStarted = func(int, int) error {
				t.Error("provider started with an inaccessible Claude configuration directory")
				return errors.New("unexpected startup")
			}
			findBubblewrap := systemBubblewrap
			var marker string
			if phase == "preflight" {
				require.NoError(t, os.Chmod(config, 0000))
			} else {
				var wrapper string
				wrapper, marker = bubblewrapBetweenStarts(t, "chmod 000 "+pyshlex.Quote(config))
				findBubblewrap = func() string { return wrapper }
			}
			_, err := new(Runner).run(o, "linux", findBubblewrap)
			require.Equal(t, "claude_read_only_sandbox_unavailable", codeOf(err))
			if marker != "" {
				require.FileExists(t, marker)
			}
		})
	}
}

func setModelTempParent(o *Options, parent string) {
	lookup := o.LookupEnv
	o.LookupEnv = func(key string) (string, bool) {
		if key == "TMPDIR" {
			return parent, parent != ""
		}
		return lookup(key)
	}
}

func testBubblewrapScratchUnderOpencodeCache(t *testing.T) {
	o := sandboxModelOptions(t, "opencode")
	home, _ := o.LookupEnv("HOME")
	cache := opencodeDirectories(home)[2]
	parent := filepath.Join(cache, "temp")
	require.NoError(t, os.Mkdir(parent, 0300))
	t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
	require.NoError(t, os.WriteFile(filepath.Join(parent, "host-only"), []byte("host"), 0600))
	setModelTempParent(&o, parent)
	model := filepath.Join(o.Worktree, "check-cache")
	script := `#!/bin/sh
engine=opencode
` + checkPrivateScratch + `
[ "$(/bin/cat "$1/temp/host-only")" = host ] || exit 25
printf approved > "$1/cache-marker" || exit 23
shift
exec "$@"
`
	require.NoError(t, os.WriteFile(model, []byte(script), 0700))
	o.Argv = append([]string{model, cache}, o.Argv...)
	_, err := new(Runner).Run(o)
	stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
	require.NoError(t, err, "%s", stderr)
	require.FileExists(t, filepath.Join(cache, "cache-marker"))
	require.NoError(t, os.Chmod(parent, 0700))
	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "host-only", entries[0].Name())
}

func testBubblewrapScratchNameCollision(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		for _, phase := range []string{"before_preflight", "after_preflight"} {
			t.Run(engine+"/"+phase, func(t *testing.T) {
				o := sandboxModelOptions(t, engine)
				parent := filepath.Join(o.Worktree, "scratch-parent")
				require.NoError(t, os.Mkdir(parent, 0700))
				setModelTempParent(&o, parent)
				model := filepath.Join(o.Worktree, "check-scratch")
				script := `#!/bin/sh
engine=$1
shift
` + checkPrivateScratch + `
exec "$@"
`
				require.NoError(t, os.WriteFile(model, []byte(script), 0700))
				o.Argv = append([]string{model, engine}, o.Argv...)
				hostPathFile := filepath.Join(parent, "host-path")
				t.Cleanup(func() {
					if data, err := os.ReadFile(hostPathFile); err == nil {
						require.NoError(t, os.Remove(string(data)))
					}
				})
				// mkdir requires the name to be unused on the host. The fixture
				// leaves an empty directory at that name through runner cleanup.
				wrapper, marker := bubblewrapAroundProbe(t, phase,
					`mkdir "$TMPDIR" && printf '%s' "$TMPDIR" > `+pyshlex.Quote(hostPathFile))
				_, err := new(Runner).run(o, "linux", func() string { return wrapper })
				stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
				require.NoError(t, err, "%s", stderr)
				require.FileExists(t, marker)
				data, err := os.ReadFile(hostPathFile)
				require.NoError(t, err)
				require.Equal(t, "/tmp", filepath.Dir(string(data)))
				entries, err := os.ReadDir(string(data))
				require.NoError(t, err)
				require.Empty(t, entries)
			})
		}
	}
}

func testBubblewrapRuntimeEnvironmentMasks(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			realHome, _ := o.LookupEnv("HOME")
			aliasParent, err := os.MkdirTemp("/tmp", "sushisoup-review-alias-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(aliasParent) })
			home := filepath.Join(aliasParent, "home")
			require.NoError(t, os.Symlink(realHome, home))
			if engine == "claude" {
				home += "//"
			}
			defaultEnv := filepath.Join(realHome, ".config", "sushisoup", "env")
			aliasedDefaultEnv := filepath.Join(home, ".config", "sushisoup", "env")
			legacyEnv := filepath.Join(realHome, ".config", "u-agents", "env")
			aliasedLegacyEnv := filepath.Join(home, ".config", "u-agents", "env")
			require.NoError(t, os.MkdirAll(filepath.Dir(defaultEnv), 0700))
			require.NoError(t, os.MkdirAll(filepath.Dir(legacyEnv), 0700))
			realBin := t.TempDir()
			bin := filepath.Join(aliasParent, "bin")
			require.NoError(t, os.Symlink(realBin, bin))
			explicitTarget := filepath.Join(realBin, "fixture-env")
			aliasedExplicitTarget := filepath.Join(bin, "fixture-env")
			explicit := filepath.Join(home, "runtime-env-link")
			require.NoError(t, os.Symlink(explicitTarget, explicit))
			require.NoError(t, os.WriteFile(filepath.Join(home, "public-home"), []byte("visible"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "public-bin"), []byte("visible"), 0600))
			for _, path := range []string{defaultEnv, legacyEnv, explicitTarget} {
				require.NoError(t, os.WriteFile(path, []byte("SYNTHETIC_SECRET=fixture\n"), 0600))
			}
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				switch key {
				case runtimeenv.FileKey:
					return explicit, true
				case "HOME":
					return home, true
				case "PATH":
					return bin + ":/usr/bin:/bin", true
				}
				return lookup(key)
			}
			model := filepath.Join(o.Worktree, "check-runtime-env")
			const script = `#!/bin/sh
[ -z "$SUSHISOUP_ENV_FILE" ] || exit 1
[ -r "$HOME/public-home" ] && [ -r "$1/public-bin" ] || exit 3
shift
while [ "$1" != -- ]; do
  if IFS= read -r value < "$1"; then exit 2; fi
  shift
done
shift
exec "$@"
`
			require.NoError(t, os.WriteFile(model, []byte(script), 0700))
			o.Argv = append([]string{model, bin, defaultEnv, aliasedDefaultEnv, legacyEnv, aliasedLegacyEnv, explicit, explicitTarget, aliasedExplicitTarget, "--"}, o.Argv...)
			_, err = new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
		})
	}
}

func testBubblewrapLoadedRuntimeEnvironment(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		for _, change := range []string{"redirect", "move", "replace", "hardlink", "hardlink_after_preflight"} {
			t.Run(engine+"/"+change, func(t *testing.T) {
				o := sandboxModelOptions(t, engine)
				root, err := os.MkdirTemp("/var/tmp", "sushisoup-loaded-env-")
				require.NoError(t, err)
				t.Cleanup(func() { _ = os.RemoveAll(root) })
				original := filepath.Join(root, "original")
				selected := filepath.Join(root, "selected")
				alternate := filepath.Join(root, "alternate")
				require.NoError(t, os.WriteFile(original, []byte("FIXTURE_SOURCE=original\n"), 0600))
				require.NoError(t, os.WriteFile(alternate, []byte("FIXTURE_SOURCE=alternate\n"), 0600))
				require.NoError(t, os.Symlink(original, selected))
				env, err := runtimeenv.Resolve(os.Getwd, []string{runtimeenv.FileKey + "=" + selected}, runtimeenv.AccountHome)
				require.NoError(t, err)
				require.Equal(t, "original", env.Get("FIXTURE_SOURCE"))
				o.RuntimeEnvFile = env.LoadedFile()
				require.Equal(t, original, o.RuntimeEnvFile.Path)

				findBubblewrap := systemBubblewrap
				var marker string
				switch change {
				case "move":
					require.NoError(t, os.Rename(original, original+"-moved"))
				case "replace":
					require.NoError(t, os.Rename(original, original+"-moved"))
					require.NoError(t, os.WriteFile(original, []byte("FIXTURE_SOURCE=replacement\n"), 0600))
				case "hardlink":
					require.NoError(t, os.Link(original, original+"-link"))
				case "hardlink_after_preflight":
					wrapper, receipt := bubblewrapBetweenStarts(t, "/bin/ln "+pyshlex.Quote(original)+" "+pyshlex.Quote(original+"-link"))
					findBubblewrap = func() string { return wrapper }
					marker = receipt
				}
				require.NoError(t, os.Remove(selected))
				require.NoError(t, os.Symlink(alternate, selected))
				lookup := o.LookupEnv
				o.LookupEnv = func(key string) (string, bool) {
					if key == runtimeenv.FileKey {
						return env.ChildLookup(key)
					}
					return lookup(key)
				}

				if change != "redirect" {
					o.OnStarted = func(int, int) error {
						t.Error("provider started without an exclusive mask for the loaded environment file")
						return errors.New("unexpected startup")
					}
					_, err := new(Runner).run(o, "linux", findBubblewrap)
					require.Equal(t, engine+"_read_only_sandbox_unavailable", codeOf(err))
					if marker != "" {
						require.FileExists(t, marker)
					}
					return
				}
				model := filepath.Join(o.Worktree, "loaded-env-fixture")
				require.NoError(t, os.WriteFile(model, []byte(`#!/bin/sh
[ -c "$1" ] && [ -c "$2" ] && [ -c "$3" ] || exit 38
shift 3
exec "$@"
`), 0700))
				o.Argv = append([]string{model, original, selected, alternate}, o.Argv...)
				_, err = new(Runner).Run(o)
				stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
				require.NoError(t, err, "%s", stderr)
			})
		}
	}
}

func TestParseHostMounts(t *testing.T) {
	mounts, err := parseHostMounts(`1 0 0:21 / / rw - tmpfs tmpfs rw
2 1 0:21 /source\040dir\134040/env\012file /alias\011dir/env\040file ro - tmpfs tmpfs rw
`)
	require.NoError(t, err)
	require.Equal(t, hostMount{device: "0:21", root: "/", point: "/", parent: "0", fsType: "tmpfs"}, mounts["1"])
	require.Equal(t, hostMount{device: "0:21", root: "/source dir\\040/env\nfile", point: "/alias\tdir/env file", parent: "1", fsType: "tmpfs", readOnly: true}, mounts["2"])
}

func TestSandboxMountReportChecksVisibleWritableMounts(t *testing.T) {
	mounts, err := parseHostMounts(`1 0 8:1 / / ro - ext4 root rw
2 1 0:7 / /dev ro - tmpfs tmpfs rw
3 2 0:8 /vdb1 /dev/vdb1 rw - devtmpfs devtmpfs rw
4 2 0:9 / /dev rw - tmpfs tmpfs rw
5 4 0:8 /null /dev/null rw - devtmpfs devtmpfs rw
`)
	require.NoError(t, err)
	safe := func() bool {
		expected := make(map[mountView]bool)
		for _, mount := range mounts {
			expected[mount.view()] = true
		}
		return sandboxMountReportSafe(mounts, nil, expected, sandboxMountPlan{}, nil, nil, mountFilePath{}, nil, nil)
	}
	require.True(t, safe(), "the private /dev covers the inherited block device")

	device := mounts["3"]
	device.parent = "4"
	mounts["3"] = device
	require.False(t, safe(), "a visible writable block device must prevent startup")
}

func TestInaccessibleWritableMountParents(t *testing.T) {
	root := t.TempDir()
	private := filepath.Join(root, "private")
	require.NoError(t, os.MkdirAll(filepath.Join(private, "daemon", "mount"), 0700))
	require.NoError(t, os.Chmod(private, 0000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(private, 0700)) })
	mount := filepath.Join(private, "daemon", "mount")
	if _, err := os.Lstat(mount); !errors.Is(err, os.ErrPermission) {
		t.Skip("test user can search the mode-000 directory")
	}

	paths, err := inaccessibleWritableMountParents(map[string]hostMount{
		"1": {point: mount},
		"2": {point: filepath.Join(private, "readonly"), readOnly: true},
		"3": {point: root},
	})
	require.NoError(t, err)
	require.Equal(t, []string{private}, paths)
}

func testBubblewrapChildOnlyMount(t *testing.T) {
	for _, kind := range []string{"runtime_env", "host_tmp", "host_tmp_dir", "host_tmp_file", "host_tmp_filesystem"} {
		for _, engine := range []string{"claude", "opencode"} {
			t.Run(kind+"/"+engine, func(t *testing.T) {
				testBubblewrapChildOnlyView(t, engine, kind)
			})
		}
	}
}

func testBubblewrapChildOnlyView(t *testing.T, engine, kind string) {
	o := sandboxModelOptions(t, engine)
	root, err := os.MkdirTemp("/var/tmp", "sushisoup-child-mount-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	alias := filepath.Join(root, "only-in-launch")
	source := "/tmp"
	var launchPrefix string
	switch kind {
	case "runtime_env":
		source = filepath.Join(root, "original")
		require.NoError(t, os.WriteFile(source, []byte("FIXTURE_SOURCE=fixture\n"), 0600))
		env, err := runtimeenv.Resolve(os.Getwd, []string{runtimeenv.FileKey + "=" + source}, runtimeenv.AccountHome)
		require.NoError(t, err)
		o.RuntimeEnvFile = env.LoadedFile()
	case "host_tmp_dir", "host_tmp_file", "host_tmp_filesystem":
		dir, err := os.MkdirTemp("/tmp", "sushisoup-child-tmp-")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		secret := filepath.Join(dir, "fixture-secret")
		require.NoError(t, os.WriteFile(secret, []byte("tmp fixture\n"), 0600))
		source = dir
		if kind == "host_tmp_file" {
			source = secret
		}
		if kind == "host_tmp_filesystem" {
			setup := "/bin/mount -t tmpfs tmpfs " + pyshlex.Quote(dir) + "\nprintf 'private fixture\\n' > " + pyshlex.Quote(secret) + "\nexec \"$@\""
			launchPrefix = pyshlex.Quote(systemUnshare()) + " --user --map-root-user --mount --propagation private -- /bin/sh -ec " + pyshlex.Quote(setup) + " fixture "
		}
	}
	info, err := os.Stat(source)
	require.NoError(t, err)
	if info.IsDir() {
		require.NoError(t, os.Mkdir(alias, 0700))
	} else {
		require.NoError(t, os.WriteFile(alias, nil, 0600))
	}
	mounts := assertBubblewrapRejectsLaunchBind(t, o, root, source, alias, launchPrefix)
	if kind == "host_tmp_filesystem" {
		host, err := readHostMounts()
		require.NoError(t, err)
		for _, mount := range mounts {
			if mount.point == alias {
				require.Equal(t, "tmpfs", mount.fsType)
				for _, parent := range host {
					require.NotEqual(t, mount.device, parent.device)
				}
			}
		}
	}
}

func testBubblewrapChildOnlyGitAncestor(t *testing.T) {
	o := sandboxModelOptions(t, "opencode")
	root, err := os.MkdirTemp("/var/tmp", "sushisoup-child-git-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home := filepath.Join(root, "home")
	gitParent := filepath.Join(root, "git-parent")
	common := filepath.Join(gitParent, "common")
	gitDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte(common+"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/fixture\n"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(common, "objects"), 0700))
	for _, dir := range opencodeDirectories(home) {
		require.NoError(t, os.MkdirAll(dir, 0700))
	}
	cache := filepath.Join(home, ".cache/opencode")
	require.NoError(t, os.MkdirAll(filepath.Join(cache, "common/objects"), 0700))
	lookup := o.LookupEnv
	o.LookupEnv = func(key string) (string, bool) {
		if key == "HOME" {
			return home, true
		}
		return lookup(key)
	}
	mounts := assertBubblewrapRejectsLaunchBind(t, o, root, cache, gitParent, "")
	var gitView, cacheView hostMount
	for _, mount := range mounts {
		switch mount.point {
		case gitParent:
			gitView = mount
		case cache:
			cacheView = mount
		}
		require.NotEqual(t, common, mount.point, "Git common must be covered by its ancestor")
	}
	require.Equal(t, cacheView.view().backing, gitView.view().backing)
	require.False(t, cacheView.readOnly)

	// Check the protected-root rule independently of the snapshot rule.
	// The real launch above used the unmodified parent snapshot.
	expected := make(map[mountView]bool)
	writable := make(map[string]mountFilePath)
	for _, mount := range mounts {
		expected[mount.view()] = true
		if slices.Contains(opencodeDirectories(home), mount.point) {
			writable[mount.point] = mount.view().backing
		}
	}
	require.True(t, sandboxMountReportSafe(mounts, nil, expected, sandboxMountPlan{}, writable, nil, mountFilePath{}, nil, nil))
	require.False(t, sandboxMountReportSafe(mounts, nil, expected, sandboxMountPlan{}, writable, []string{common}, mountFilePath{}, nil, nil))
}

func assertBubblewrapRejectsLaunchBind(t *testing.T, o Options, root, source, alias, launchPrefix string) map[string]hostMount {
	t.Helper()
	report := filepath.Join(root, "report")
	diagnostics := filepath.Join(root, "launch-stderr")
	o.OnStarted = func(int, int) error {
		t.Error("provider started with an unmasked inherited view")
		return errors.New("unexpected startup")
	}
	model := filepath.Join(o.Worktree, "unexpected-provider")
	require.NoError(t, os.WriteFile(model, []byte("#!/bin/sh\nprintf 'provider executed\\n'\n"), 0700))
	o.Argv = []string{model}
	wrapper := filepath.Join(root, "bwrap-fixture")
	bwrap := pyshlex.Quote(systemBubblewrap())
	script := `#!/bin/bash
copy_report() {
  local receipt
  IFS= read -r -d '' receipt || return 1
  printf '%s\0' "$receipt" > ` + pyshlex.Quote(report) + `
  printf '%s\0' "$receipt"
  /usr/bin/tee -a ` + pyshlex.Quote(report) + `
}
for arg do
  if [ "$arg" = sandbox-launch ]; then
    args=()
    for value do
      if [ "$value" = --chdir ]; then
        args+=(--ro-bind ` + pyshlex.Quote(source) + " " + pyshlex.Quote(alias) + `)
      fi
      args+=("$value")
    done
    ` + launchPrefix + bwrap + ` "${args[@]}" 2> ` + pyshlex.Quote(diagnostics) + ` | copy_report
    exit "$?"
  fi
done
exec ` + bwrap + ` "$@"
`
	require.NoError(t, os.WriteFile(wrapper, []byte(script), 0700))
	_, err := new(Runner).run(o, "linux", func() string { return wrapper })
	require.Equal(t, o.Engine+"_read_only_sandbox_unavailable", codeOf(err))
	data, err := os.ReadFile(report)
	stderr, _ := os.ReadFile(diagnostics)
	require.NoError(t, err, "%s", stderr)
	require.True(t, strings.HasPrefix(string(data), "\002"))
	require.Contains(t, string(data), alias)
	require.NotContains(t, string(data), "provider executed")
	_, mountReport, found := strings.Cut(string(data), "\002")
	require.True(t, found)
	mountReport, _, found = strings.Cut(mountReport, "\000")
	require.True(t, found)
	mounts, err := parseHostMounts(mountReport)
	require.NoError(t, err)
	return mounts
}

func testBubblewrapSharedMountPropagation(t *testing.T, root string) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			dir := filepath.Join(root, engine)
			model := filepath.Join(o.Worktree, "shared-mount-fixture")
			require.NoError(t, os.WriteFile(model, []byte(`#!/bin/sh
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
  [ ! -f "$1/done" ] || break
  /bin/sleep 0.1
done
[ -f "$1/done" ] && [ ! -e "$1/incoming/fixture-secret" ] || exit 47
shift
exec "$@"
`), 0700))
			o.Argv = append([]string{model, dir}, o.Argv...)
			o.OnStarted = func(int, int) error {
				return os.WriteFile(filepath.Join(dir, "request"), nil, 0600)
			}
			_, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
			require.FileExists(t, filepath.Join(dir, "incoming", "fixture-secret"))
		})
	}
}

func testBubblewrapOpencodeHostSubmount(t *testing.T, root string) {
	home := filepath.Join(root, "opencode-home")
	require.FileExists(t, filepath.Join(home, ".cache/opencode/foreign/fixture-secret"))
	assertBubblewrapOpencodeRejectsMount(t, sandboxModelOptions(t, "opencode"), home)
}

func testBubblewrapOpencodeGitBind(t *testing.T, root, homeName, gitPath, cachePath string) {
	o := sandboxModelOptions(t, "opencode")
	o.Worktree = filepath.Join(root, "linked")
	o.LogDir = filepath.Join(o.Worktree, "sandbox-logs-"+homeName)
	home := filepath.Join(root, homeName)
	commonDir, err := exec.Command("git", "-C", o.Worktree, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	require.NoError(t, err)
	commonInfo, err := os.Stat(filepath.Join(strings.TrimSpace(string(commonDir)), gitPath))
	require.NoError(t, err)
	cacheInfo, err := os.Stat(filepath.Join(home, ".cache/opencode", cachePath))
	require.NoError(t, err)
	require.True(t, os.SameFile(cacheInfo, commonInfo))
	assertBubblewrapOpencodeRejectsMount(t, o, home)
}

func assertBubblewrapOpencodeRejectsMount(t *testing.T, o Options, home string) {
	t.Helper()
	lookup := o.LookupEnv
	o.LookupEnv = func(key string) (string, bool) {
		if key == "HOME" {
			return home, true
		}
		return lookup(key)
	}
	model := filepath.Join(o.Worktree, "unexpected-provider")
	require.NoError(t, os.WriteFile(model, []byte("#!/bin/sh\nprintf 'provider executed\\n' >&2\n"), 0700))
	t.Cleanup(func() { _ = os.Remove(model) })
	o.Argv = []string{model}
	o.OnStarted = func(int, int) error {
		t.Error("provider started with an unauthorized writable mount")
		return errors.New("unexpected startup")
	}
	_, err := new(Runner).Run(o)
	require.Equal(t, "opencode_read_only_sandbox_unavailable", codeOf(err))
	stderr, err := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
	if !errors.Is(err, os.ErrNotExist) {
		require.NoError(t, err)
		require.NotContains(t, string(stderr), "provider executed")
	}
}

func testBubblewrapInheritedHostTmp(t *testing.T, root string) {
	alias := filepath.Join(root, "ancestor-view/tmp")
	var descendantViews []string
	for _, prefix := range []string{"tmp", "nested-tmp"} {
		dir := filepath.Join(root, prefix+"-dir-view")
		file := filepath.Join(root, prefix+"-file-view")
		descendantViews = append(descendantViews, dir, file)
		for _, path := range []string{file, filepath.Join(dir, "fixture-secret")} {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "tmp fixture\n", string(data))
		}
	}
	tmpInfo, err := os.Stat("/tmp")
	require.NoError(t, err)
	aliasInfo, err := os.Stat(alias)
	require.NoError(t, err)
	require.True(t, os.SameFile(tmpInfo, aliasInfo))
	file, err := os.CreateTemp("/tmp", "sushisoup-host-view-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(file.Name()) })
	require.NoError(t, file.Close())
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			model := filepath.Join(o.Worktree, "ancestor-mount-fixture")
			require.NoError(t, os.WriteFile(model, []byte(`#!/bin/sh
[ -d "$1" ] && [ ! -e "$1/$2" ] || exit 47
shift 2
for i in 1 2; do
  [ ! -e "$1/fixture-secret" ] && [ -c "$2" ] || exit 48
  shift 2
done
exec "$@"
`), 0700))
			args := append([]string{model, alias, filepath.Base(file.Name())}, descendantViews...)
			o.Argv = append(args, o.Argv...)
			_, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
		})
	}
}

// The surrounding mount namespace supplies real bind views while the test and
// bubblewrap run as an unprivileged account.
func testBubblewrapInheritedRuntimeEnvironment(t *testing.T, root, inner string) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			original := filepath.Join(root, "source fs", "secret dir", "loaded env")
			directoryView := filepath.Join(root, "outside", "dir view", "loaded env")
			fileView := filepath.Join(root, "outside", "file view")
			nestedView := filepath.Join(inner, "child mount", "loaded env")
			blocked := os.Getenv("SUSHISOUP_TEST_ENV_BIND_INACCESSIBLE") == "1"
			selected := original
			if !blocked && engine == "opencode" {
				selected = fileView
			}
			env, err := runtimeenv.Resolve(os.Getwd, []string{runtimeenv.FileKey + "=" + selected}, runtimeenv.AccountHome)
			require.NoError(t, err)
			require.Equal(t, "fixture", env.Get("FIXTURE_SOURCE"))
			o.RuntimeEnvFile = env.LoadedFile()
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				if key == "PATH" {
					return inner + ":/usr/bin:/bin", true
				}
				return lookup(key)
			}
			if blocked {
				_, err := os.Lstat(directoryView)
				require.ErrorIs(t, err, os.ErrPermission)
				o.OnStarted = func(int, int) error {
					t.Error("provider started with an unverifiable inherited bind view")
					return errors.New("unexpected startup")
				}
				_, err = new(Runner).Run(o)
				require.Equal(t, engine+"_read_only_sandbox_unavailable", codeOf(err))
				return
			}
			paths := []string{original, directoryView, fileView, nestedView}
			originalInfo, err := os.Lstat(original)
			require.NoError(t, err)
			for _, view := range paths[1:] {
				info, err := os.Lstat(view)
				require.NoError(t, err)
				require.True(t, os.SameFile(originalInfo, info), "%s", view)
			}
			model := filepath.Join(o.Worktree, "inherited-env-fixture")
			require.NoError(t, os.WriteFile(model, []byte(`#!/bin/sh
for path in "$1" "$2" "$3" "$4"; do
  [ -c "$path" ] || { printf 'unmasked view: %s\n' "$path" >&2; exit 39; }
done
shift 4
exec "$@"
`), 0700))
			o.Argv = append(append([]string{model}, paths...), o.Argv...)
			_, err = new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
		})
	}
}

func testBubblewrapRenamedRuntimeEnvironment(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			original, _ := o.LookupEnv("HOME")
			alias := filepath.Join(t.TempDir(), "home-alias")
			require.NoError(t, os.Symlink(original, alias))
			defaultSuffix := ".config/sushisoup/env"
			require.NoError(t, os.MkdirAll(filepath.Join(original, ".config/sushisoup"), 0700))
			for _, suffix := range []string{defaultSuffix, "explicit-env"} {
				require.NoError(t, os.WriteFile(filepath.Join(original, suffix), []byte("fixture-secret\n"), 0600))
			}
			moved := original + "-moved"
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				switch key {
				case "HOME":
					return alias, true
				case runtimeenv.FileKey:
					// Mount sources are already pinned when masking reads this key.
					require.NoError(t, os.Rename(original, moved))
					t.Cleanup(func() { _ = os.Rename(moved, original) })
					return filepath.Join(alias, "explicit-env"), true
				}
				return lookup(key)
			}
			model := filepath.Join(o.Worktree, "check-pinned-env")
			script := `#!/bin/sh
for path in "$1" "$2" "$3" "$4"; do
  [ -c "$path" ] || exit 23
done
shift 4
exec "$@"
`
			require.NoError(t, os.WriteFile(model, []byte(script), 0700))
			o.Argv = append([]string{model, filepath.Join(original, defaultSuffix), filepath.Join(alias, defaultSuffix),
				filepath.Join(original, "explicit-env"), filepath.Join(alias, "explicit-env")}, o.Argv...)
			_, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
		})
	}
}

func testBubblewrapRuntimeEnvironmentAppears(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			home, _ := o.LookupEnv("HOME")
			path := filepath.Join(home, ".config/sushisoup/env")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
			wrapper, marker := bubblewrapBetweenStarts(t, "printf fixture-secret > "+pyshlex.Quote(path))
			o.OnStarted = func(int, int) error {
				t.Error("provider started with an unmasked runtime environment file")
				return errors.New("unexpected startup")
			}
			_, err := new(Runner).run(o, "linux", func() string { return wrapper })
			require.FileExists(t, marker)
			require.Equal(t, engine+"_read_only_sandbox_unavailable", codeOf(err))
		})
	}
}

func testBubblewrapRuntimeEnvironmentAppearsAtApproval(t *testing.T) {
	run := func(t *testing.T, engine string, redirect bool) {
		o := sandboxModelOptions(t, engine)
		service, err := os.MkdirTemp("/tmp", "sushisoup-service-")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(service) })
		o.ServiceDir = service
		const secret = "synthetic-secret\n"
		explicit := "new-env"
		candidate := filepath.Join(service, explicit)
		publish := "printf '%s' " + pyshlex.Quote(secret) + " >" + pyshlex.Quote(candidate)
		if redirect {
			oldLeaf := filepath.Join(service, "old", "leaf")
			newLeaf := filepath.Join(service, "new", "leaf")
			require.NoError(t, os.MkdirAll(oldLeaf, 0700))
			require.NoError(t, os.MkdirAll(newLeaf, 0700))
			link := filepath.Join(service, "link")
			require.NoError(t, os.Symlink(oldLeaf, link))
			candidate = filepath.Join(filepath.Dir(newLeaf), explicit)
			require.NoError(t, os.WriteFile(candidate, []byte(secret), 0600))
			explicit = "link/../" + explicit
			publish = "/bin/rm " + pyshlex.Quote(link) +
				" && /bin/ln -s " + pyshlex.Quote(newLeaf) + " " + pyshlex.Quote(link)
		}
		lookup := o.LookupEnv
		o.LookupEnv = func(key string) (string, bool) {
			if key == runtimeenv.FileKey {
				return explicit, true
			}
			return lookup(key)
		}
		model := filepath.Join(o.Worktree, "approval-fixture")
		require.NoError(t, os.WriteFile(model, []byte(`#!/bin/sh
printf 'provider executed\n' >&2
IFS= read -r value < "$1" && printf '%s\n' "$value" >&2
exit 35
`), 0700))
		o.Argv = []string{model, candidate}
		o.OnStarted = func(int, int) error {
			t.Error("provider started with a newly created runtime environment file")
			return errors.New("unexpected startup")
		}
		wrapper := filepath.Join(service, "bwrap-fixture")
		stderr := filepath.Join(service, "namespace-stderr")
		bwrap := pyshlex.Quote(systemBubblewrap())
		// Release the actual mount-ready byte only after exposing the
		// candidate on the host. The private /tmp hides it inside bwrap.
		script := `#!/bin/sh
for arg do
  if [ "$arg" = sandbox-launch ]; then
    ` + bwrap + ` "$@" 2>` + pyshlex.Quote(stderr) + ` | {
      ready=$(/usr/bin/dd bs=1 count=1 status=none) || exit 36
      [ "$ready" = "$(printf '\002')" ] || exit 37
      ` + publish + ` || exit 38
      printf '%s' "$ready"
      exec /bin/cat
    }
    exit "$?"
  fi
done
exec ` + bwrap + ` "$@"
`
		require.NoError(t, os.WriteFile(wrapper, []byte(script), 0700))
		_, err = new(Runner).run(o, "linux", func() string { return wrapper })
		require.Equal(t, engine+"_read_only_sandbox_unavailable", codeOf(err))
		value, err := os.ReadFile(pathutil.Join(service, explicit))
		require.NoError(t, err)
		require.Equal(t, secret, string(value))
		diagnostics, err := os.ReadFile(stderr)
		require.NoError(t, err)
		require.Empty(t, diagnostics)
	}
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine+"/created", func(t *testing.T) { run(t, engine, false) })
		t.Run(engine+"/redirected", func(t *testing.T) { run(t, engine, true) })
	}
}

func testBubblewrapLaunchTmpIdentity(t *testing.T) {
	for _, exists := range []bool{true, false} {
		t.Run(strconv.FormatBool(exists), func(t *testing.T) {
			o := sandboxModelOptions(t, "claude")
			base, err := os.MkdirTemp("/var/tmp", "sushisoup-config-identity-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(base) })
			config := filepath.Join(base, "claude")
			if exists {
				require.NoError(t, os.Mkdir(config, 0700))
			}
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				if key == "CLAUDE_CONFIG_DIR" {
					return config, true
				}
				return lookup(key)
			}
			target := "/tmp"
			if alias, ok := os.LookupEnv("SUSHISOUP_TEST_HOST_TMP_OUTSIDE_BIND_ALIAS"); ok {
				target = alias
			}
			wrapper, marker := bubblewrapBetweenStarts(t, "rm -rf "+pyshlex.Quote(config)+
				" && ln -s "+pyshlex.Quote(target)+" "+pyshlex.Quote(config))
			o.OnStarted = func(int, int) error {
				t.Error("provider started with an effective /tmp root alias")
				return errors.New("unexpected startup")
			}
			_, err = new(Runner).run(o, "linux", func() string { return wrapper })
			require.FileExists(t, marker)
			require.Equal(t, "claude_read_only_sandbox_unavailable", codeOf(err))
		})
	}
}

func testBubblewrapMasksAfterApproval(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			initial := filepath.Join(o.Worktree, "config")
			moved := filepath.Join(o.Worktree, "moved-config")
			approved := filepath.Join(o.Worktree, "approved")
			require.NoError(t, os.Mkdir(initial, 0700))
			secret := filepath.Join(initial, "private-env")
			require.NoError(t, os.WriteFile(secret, []byte("fixture-secret\n"), 0600))
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				switch key {
				case runtimeenv.FileKey:
					return secret, true
				case "PATH":
					return initial + ":/usr/bin:/bin", true
				}
				return lookup(key)
			}
			model := filepath.Join(o.Worktree, "check-moved-mask")
			script := `#!/bin/sh
while [ ! -e "$1" ]; do /bin/sleep 0.01; done
[ -c "$2" ] || exit 23
shift 2
exec "$@"
`
			require.NoError(t, os.WriteFile(model, []byte(script), 0700))
			o.Argv = append([]string{model, approved, filepath.Join(moved, "private-env")}, o.Argv...)
			o.OnStarted = func(int, int) error {
				if err := os.Rename(initial, moved); err != nil {
					return err
				}
				return os.WriteFile(approved, nil, 0600)
			}
			_, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
		})
	}
}

func testBubblewrapRelativeHome(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			o.ServiceDir = filepath.Join(o.Worktree, "service")
			relativeHome := "--"
			home := filepath.Join(o.Worktree, relativeHome)
			if engine == "opencode" {
				service, err := os.MkdirTemp("/var/tmp", "sushisoup-service-")
				require.NoError(t, err)
				t.Cleanup(func() { _ = os.RemoveAll(service) })
				o.ServiceDir = service
				home, _ = o.LookupEnv("HOME")
				relativeHome, err = filepath.Rel(o.ServiceDir, home)
				require.NoError(t, err)
			}
			paths := []string{
				filepath.Join(o.ServiceDir, relativeHome, ".config/sushisoup/env"),
				filepath.Join(o.Worktree, relativeHome, ".config/sushisoup/env"),
				filepath.Join(o.ServiceDir, "explicit-env"),
				filepath.Join(o.Worktree, "explicit-env"),
			}
			for _, path := range paths {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				require.NoError(t, os.WriteFile(path, []byte("synthetic-secret\n"), 0600))
			}
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				switch key {
				case "HOME":
					return relativeHome, true
				case runtimeenv.FileKey:
					return "explicit-env", true
				}
				return lookup(key)
			}
			model := filepath.Join(o.Worktree, "relative-home-fixture")
			require.NoError(t, os.WriteFile(model, []byte(`#!/bin/sh
for path in "$1" "$2" "$3" "$4"; do
  [ ! -e "$path" ] || [ -c "$path" ] || exit 35
done
shift 4
exec "$@"
`), 0700))
			o.Argv = append(append([]string{model}, paths...), o.Argv...)
			_, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
		})
	}
}

func testBubblewrapSymlinkParentHome(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			root, err := os.MkdirTemp("/var/tmp", "sushisoup-sandbox-home-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			o.ServiceDir = filepath.Join(root, "service")
			require.NoError(t, os.Mkdir(o.ServiceDir, 0700))
			serviceHome := filepath.Join(root, "service-home")
			worktreeHome := filepath.Join(root, "worktree-home")
			for base, target := range map[string]string{o.ServiceDir: serviceHome, o.Worktree: worktreeHome} {
				leaf := filepath.Join(target, "leaf")
				require.NoError(t, os.MkdirAll(leaf, 0700))
				require.NoError(t, os.Symlink(leaf, filepath.Join(base, "home-link")))
			}
			const home = "home-link/.."
			const explicit = "home-link/../explicit-env"
			paths := make([]string, 0, 8)
			for _, dir := range []string{serviceHome, worktreeHome, o.ServiceDir, o.Worktree} {
				envFile := filepath.Join(dir, ".config/sushisoup/env")
				require.NoError(t, os.MkdirAll(filepath.Dir(envFile), 0700))
				for _, path := range []string{envFile, filepath.Join(dir, "explicit-env")} {
					require.NoError(t, os.WriteFile(path, []byte("FIXTURE_SOURCE="+dir+"\n"), 0600))
					paths = append(paths, path)
				}
				for _, path := range opencodeDirectories(dir) {
					require.NoError(t, os.MkdirAll(path, 0700))
				}
			}
			resolved, err := runtimeenv.Resolve(func() (string, error) { return o.ServiceDir, nil },
				[]string{"HOME=" + home}, runtimeenv.AccountHome)
			require.NoError(t, err)
			require.Equal(t, serviceHome, resolved.Get("FIXTURE_SOURCE"))
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				switch key {
				case "HOME":
					return home, true
				case runtimeenv.FileKey:
					return explicit, true
				}
				return lookup(key)
			}
			model := filepath.Join(o.Worktree, "symlink-home-fixture")
			require.NoError(t, os.WriteFile(model, []byte(`#!/bin/sh
set -eu
engine=$1 service_home=$2 worktree_home=$3
shift 3
if [ "$engine" = opencode ]; then
  [ "$HOME" = "$service_home" ]
else
  [ "$HOME" = "home-link/.." ]
fi
for dir in .local/share/opencode .local/state/opencode .cache/opencode; do
  if [ "$engine" = opencode ]; then
    printf 'allowed\n' > "$HOME/$dir/fixture-write"
  fi
  if (printf forbidden > "$worktree_home/$dir/fixture-write") 2>/dev/null; then exit 30; fi
done
for n in 1 2 3 4 5 6 7 8; do
  [ -c "$1" ]
  shift
done
exec "$@"
`), 0700))
			o.Argv = append(append([]string{model, engine, serviceHome, worktreeHome}, paths...), o.Argv...)
			_, err = new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
			for _, dir := range []string{serviceHome, worktreeHome, o.ServiceDir, o.Worktree} {
				for _, path := range opencodeDirectories(dir) {
					target := filepath.Join(path, "fixture-write")
					if dir == serviceHome && engine == "opencode" {
						require.FileExists(t, target)
					} else {
						require.NoFileExists(t, target)
					}
				}
			}
		})
	}
}

func testBubblewrapOpencodeWritePathAuthorization(t *testing.T) {
	for _, layout := range []string{"missing_service_dir", "service_dir_via_worktree", "relative_via_worktree", "absolute_via_worktree", "xdg_via_worktree"} {
		t.Run(layout, func(t *testing.T) {
			o := sandboxModelOptions(t, "opencode")
			approved, _ := o.LookupEnv("HOME")
			service := t.TempDir()
			require.NoError(t, os.Symlink(approved, filepath.Join(o.Worktree, "escape")))
			require.NoError(t, os.Symlink(o.Worktree, filepath.Join(service, "untrusted")))
			home := approved
			o.ServiceDir = service
			switch layout {
			case "missing_service_dir":
				o.ServiceDir = ""
				var err error
				home, err = filepath.Rel(o.Worktree, approved)
				require.NoError(t, err)
			case "service_dir_via_worktree":
				o.ServiceDir = filepath.Join(service, "untrusted")
				home = "escape"
			case "relative_via_worktree":
				home = "untrusted/escape"
			case "absolute_via_worktree":
				home = pathutil.Join(service, "untrusted", "..", filepath.Base(approved))
				require.NoError(t, os.Symlink(approved, filepath.Join(filepath.Dir(o.Worktree), filepath.Base(approved)+"-safe")))
				home += "-safe"
			case "xdg_via_worktree":
				cache := filepath.Join(approved, ".cache/opencode")
				original := cache + "-original"
				require.NoError(t, os.Rename(cache, original))
				require.NoError(t, os.Symlink(original, filepath.Join(o.Worktree, "cache-escape")))
				require.NoError(t, os.Symlink(filepath.Join(o.Worktree, "cache-escape"), cache))
			}
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				if key == "HOME" {
					return home, true
				}
				return lookup(key)
			}
			o.OnStarted = func(int, int) error {
				t.Error("provider started with an XDG mount authorized through the worktree")
				return errors.New("unexpected startup")
			}
			_, err := new(Runner).Run(o)
			require.Equal(t, "opencode_read_only_sandbox_unavailable", codeOf(err))
		})
	}
}

func testBubblewrapMovedLaunchMasks(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		for _, phase := range []string{"after_preflight", "before_launch"} {
			t.Run(engine+"/"+phase, func(t *testing.T) {
				o := sandboxModelOptions(t, engine)
				initial := filepath.Join(o.Worktree, "config")
				moved := filepath.Join(o.Worktree, "moved-config")
				require.NoError(t, os.Mkdir(initial, 0700))
				secret := filepath.Join(initial, "private-env")
				require.NoError(t, os.WriteFile(secret, []byte("fixture-secret\n"), 0600))
				lookup := o.LookupEnv
				o.LookupEnv = func(key string) (string, bool) {
					switch key {
					case runtimeenv.FileKey:
						return secret, true
					case "PATH":
						return initial + ":/usr/bin:/bin", true
					}
					return lookup(key)
				}
				model := filepath.Join(o.Worktree, "check-moved-mask")
				script := `#!/bin/sh
[ -c "$1" ] && [ -c "$2" ] || exit 23
shift 2
exec "$@"
`
				require.NoError(t, os.WriteFile(model, []byte(script), 0700))
				o.Argv = append([]string{model, secret, filepath.Join(moved, "private-env")}, o.Argv...)
				// Leave an empty mountpoint so bwrap can restore the
				// pinned child over its original name on the read-only parent.
				wrapper, marker := bubblewrapAroundProbe(t, phase, "mv "+pyshlex.Quote(initial)+" "+pyshlex.Quote(moved)+
					" && mkdir "+pyshlex.Quote(initial))
				if phase == "before_launch" {
					o.OnStarted = func(int, int) error {
						t.Error("provider started after its launch mask projections changed")
						return errors.New("unexpected startup")
					}
				}
				_, err := new(Runner).run(o, "linux", func() string { return wrapper })
				require.FileExists(t, marker)
				if phase == "before_launch" {
					require.Equal(t, engine+"_read_only_sandbox_unavailable", codeOf(err))
				} else {
					stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
					require.NoError(t, err, "%s", stderr)
				}
			})
		}
	}
}

func testBubblewrapLiveDeletedSuffix(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		t.Run(engine, func(t *testing.T) {
			o := sandboxModelOptions(t, engine)
			dir := filepath.Join(t.TempDir(), "config (deleted)")
			file := filepath.Join(dir, "runtime-env (deleted)")
			require.NoError(t, os.Mkdir(dir, 0700))
			require.NoError(t, os.WriteFile(file, []byte("fixture-secret\n"), 0600))
			lookup := o.LookupEnv
			o.LookupEnv = func(key string) (string, bool) {
				switch key {
				case runtimeenv.FileKey:
					return file, true
				case "PATH":
					return dir + ":/usr/bin:/bin", true
				}
				return lookup(key)
			}
			model := filepath.Join(o.Worktree, "check-live-env")
			require.NoError(t, os.WriteFile(model, []byte("#!/bin/sh\n[ -c \"$1\" ] || exit 23\nshift\nexec \"$@\"\n"), 0700))
			o.Argv = append([]string{model, file}, o.Argv...)
			_, err := new(Runner).Run(o)
			stderr, _ := os.ReadFile(filepath.Join(o.LogDir, "stderr.log"))
			require.NoError(t, err, "%s", stderr)
		})
	}
}

// The test shim runs the real preflight, then changes one fixture before the
// second invocation. Extra file descriptors pass through to both bwrap calls.
func bubblewrapBetweenStarts(t *testing.T, afterProbe string) (path, marker string) {
	t.Helper()
	return bubblewrapAroundProbe(t, "after_preflight", afterProbe)
}

func bubblewrapAroundProbe(t *testing.T, phase, action string) (path, marker string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "bwrap-fixture")
	marker = path + ".probe"
	bwrap := pyshlex.Quote(systemBubblewrap())
	probe := bwrap + ` "$@"`
	commands := []string{probe, action}
	launch := ""
	switch phase {
	case "before_preflight":
		slices.Reverse(commands)
	case "before_launch":
		commands = []string{probe}
		launch = action + " || exit \"$?\"\n"
	}
	script := `#!/bin/sh
PATH=/usr/bin:/bin
for arg do
  if [ "$arg" = sandbox-preflight ]; then
    ` + strings.Join(commands, ` || exit "$?"
    `) + ` || exit "$?"
    touch ` + pyshlex.Quote(marker) + `
    exit "$?"
  fi
done
` + launch + `exec ` + bwrap + ` "$@"
`
	require.NoError(t, os.WriteFile(path, []byte(script), 0700))
	return path, marker
}

func TestLinuxBubblewrapProcessGroups(t *testing.T) {
	requireReviewSandbox(t, "linux")
	testReviewSandboxGroups(t)
}

func TestDarwinReviewSandboxProcessGroups(t *testing.T) {
	requireReviewSandbox(t, "darwin")
	testReviewSandboxGroups(t)
}

func testReviewSandboxGroups(t *testing.T) {
	t.Helper()
	for _, engine := range []string{"claude", "opencode"} {
		for _, scenario := range []string{"rejected", "timeout"} {
			t.Run(engine+"/"+scenario, func(t *testing.T) {
				o := sandboxModelOptions(t, engine)
				o.Argv[len(o.Argv)-1] = "sandbox-parent"
				listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				require.NoError(t, err)
				defer listener.Close()
				o.Argv = append(o.Argv, listener.Addr().String())
				o.Deadline = time.Now().Add(2 * time.Second)
				require.NoError(t, listener.SetDeadline(o.Deadline))
				refused := errors.New("start refused")
				var group int
				var conn *net.TCPConn
				o.OnStarted = func(pid, pgid int) error {
					group = pgid
					if pid != pgid {
						return errors.New("expected an owned process group")
					}
					conn, err = listener.AcceptTCP()
					if err != nil {
						return err
					}
					if scenario == "rejected" {
						return refused
					}
					return nil
				}
				_, err = new(Runner).Run(o)
				if conn != nil {
					defer conn.Close()
				}
				if scenario == "rejected" {
					require.ErrorIs(t, err, refused)
				} else {
					require.Equal(t, "deadline_exceeded", codeOf(err))
				}
				require.ErrorIs(t, syscall.Kill(-group, 0), syscall.ESRCH)
				require.NotNil(t, conn)
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
				_, err = conn.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF, "descendant still holds the connection")
			})
		}
	}
}

func TestLinuxBubblewrapRefusesBeforeStart(t *testing.T) {
	for _, engine := range []string{"claude", "opencode"} {
		scenarios := []string{"missing-bwrap", "missing-gitdir", "failed-probe", "failed-launch"}
		if engine == "opencode" {
			scenarios = append(scenarios, "missing-opencode-bind")
		}
		for _, scenario := range scenarios {
			t.Run(engine+"/"+scenario, func(t *testing.T) {
				o := sandboxModelOptions(t, engine)
				o.OnStarted = func(int, int) error { t.Fatal("recorded a sandbox process"); return nil }
				path := filepath.Join(t.TempDir(), "bwrap-fixture")
				probeLog := path + ".called"
				script := "#!/bin/sh\ntouch \"$0.called\"\nexit 1\n"
				if scenario == "failed-launch" {
					script = "#!/bin/sh\nfor arg do [ \"$arg\" != sandbox-preflight ] || exit 0; done\ntouch \"$0.called\"\nexit 1\n"
				}
				require.NoError(t, os.WriteFile(path, []byte(script), 0700))
				lookup := o.LookupEnv
				o.LookupEnv = func(key string) (string, bool) {
					if key == "PATH" {
						return "/usr/bin:/bin", true
					}
					return lookup(key)
				}
				switch scenario {
				case "missing-bwrap":
					path = ""
				case "missing-gitdir":
					require.NoError(t, os.WriteFile(filepath.Join(o.Worktree, ".git"), []byte("gitdir: missing\n"), 0600))
				case "missing-opencode-bind":
					home, _ := o.LookupEnv("HOME")
					require.NoError(t, os.Remove(opencodeDirectories(home)[2]))
				}
				_, err := new(Runner).run(o, "linux", func() string { return path })
				require.Equal(t, engine+"_read_only_sandbox_unavailable", codeOf(err))
				if scenario == "failed-probe" || scenario == "failed-launch" {
					require.FileExists(t, probeLog)
				} else {
					require.NoFileExists(t, probeLog)
				}
			})
		}
	}
}
func codeOf(err error) string {
	var typed *reviewprotocol.Error
	if errors.As(err, &typed) {
		if typed.Code != "" {
			return typed.Code
		}
		return typed.Class
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

func TestStreamOutcomes(t *testing.T) {
	for _, tc := range []struct {
		mode, want string
		limit      int64
	}{
		{"output-exact", "", int64(len(cleanStream()))}, {"output-plus-one", "output_limit_exceeded", int64(len(cleanStream()))},
		{"clean", "", 0}, {"epipe", "", 0}, {"environment", "", 0},
		{"malformed", "malformed_stream", 0}, {"utf8", "malformed_stream", 0}, {"truncated", "truncated_stream", 0}, {"provider", "provider_failure", 0}, {"duplicate", "missing_or_duplicate_terminal", 0}, {"missing", "missing_or_duplicate_terminal", 0}, {"nonzero", "nonzero_exit", 0},
		{"stderr-limit", "output_limit_exceeded", 49152}, {"both-limit", "output_limit_exceeded", 49152}, {"event-limit", "event_limit_exceeded", 0},
		{"held-pipe", "deadline_exceeded", 0}, {"descendants", "descendants_remaining", 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			o := modelOptions(t, tc.mode)
			o.MaxOutputBytes = tc.limit
			if tc.mode == "held-pipe" {
				o.Deadline = time.Now().Add(150 * time.Millisecond)
			}
			result, err := new(Runner).Run(o)
			if codeOf(err) != tc.want {
				t.Fatalf("want %s got %s (%v)", tc.want, codeOf(err), err)
			}
			if err == nil && result.(*pyjson.Object).Get("status") != "clean" {
				t.Fatal("result")
			}
		})
	}
}

func TestCancelBeforeStdinAndIgnoredTerm(t *testing.T) {
	t.Run("before first write", func(t *testing.T) {
		o := modelOptions(t, "clean")
		var started bool
		o.OnStarted = func(int, int) error { started = true; return nil }
		o.Cancelled = func() bool { return true }
		_, err := new(Runner).Run(o)
		if !started || codeOf(err) != "cancelled" {
			t.Fatalf("started=%t error=%v", started, err)
		}
		raw, err := os.ReadFile(filepath.Join(o.LogDir, "stdout.jsonl"))
		if err != nil || len(raw) != 0 {
			t.Fatalf("read output before cancellation: %q %v", raw, err)
		}
	})
	t.Run("ignored TERM", func(t *testing.T) {
		o := modelOptions(t, "ignore-term")
		var ready atomic.Bool
		o.Cancelled = ready.Load
		o.OnEvent = func(*pyjson.Object) error { ready.Store(true); return nil }
		_, err := new(Runner).Run(o)
		if codeOf(err) != "cancelled" {
			t.Fatal(err)
		}
	})
}

func TestCleanupUncertain(t *testing.T) {
	var signals []syscall.Signal
	err := reconcileGroup(func(sig syscall.Signal) error { signals = append(signals, sig); return syscall.EPERM }, func() bool { return true }, time.Millisecond, time.Millisecond)
	var typed *reviewprotocol.Error
	if !errors.As(err, &typed) || typed.Code != "process_cleanup_uncertain" || !typed.Uncertain {
		t.Fatal(err)
	}
	if len(signals) != 2 || signals[0] != syscall.SIGTERM || signals[1] != syscall.SIGKILL {
		t.Fatal(signals)
	}
}

func TestSiblingCancellation(t *testing.T) {
	var cancelled atomic.Bool
	ready := make(chan struct{})
	sibling := modelOptions(t, "ignore-term")
	sibling.Cancelled = cancelled.Load
	sibling.OnEvent = func(*pyjson.Object) error {
		select {
		case <-ready:
		default:
			close(ready)
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { _, err := new(Runner).Run(sibling); done <- err }()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("sibling never emitted readiness")
	}
	failed := modelOptions(t, "malformed")
	_, err := new(Runner).Run(failed)
	if codeOf(err) != "malformed_stream" {
		t.Fatal(err)
	}
	cancelled.Store(true)
	select {
	case err := <-done:
		if codeOf(err) != "cancelled" {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sibling did not stop")
	}
}

func TestValidationErrorClasses(t *testing.T) {
	for _, class := range []string{"ValueError", "TypeError", "ReviewResultError", "KeyError", "AttributeError"} {
		t.Run(class, func(t *testing.T) {
			o := modelOptions(t, "clean")
			o.Validate = func(any) error { return &reviewprotocol.Error{Class: class} }
			_, err := new(Runner).Run(o)
			want := class
			if class == "ValueError" || class == "TypeError" || class == "ReviewResultError" {
				want = "invalid_final_result"
			}
			if codeOf(err) != want {
				t.Fatalf("%v", err)
			}
		})
	}
}

func TestCallbackPanicCleansUpOwnedGroup(t *testing.T) {
	o := modelOptions(t, "ignore-term")
	o.OnEvent = func(*pyjson.Object) error { panic("injected callback panic") }
	_, err := new(Runner).Run(o)
	if codeOf(err) != "RuntimeError" {
		t.Fatal(err)
	}
}

func TestSandboxRefusalAndProviderTips(t *testing.T) {
	root := t.TempDir()
	if _, err := SandboxArgv([]string{"claude"}, root, "linux", false, 123); codeOf(err) != "claude_read_only_sandbox_unavailable" {
		t.Fatal(err)
	}
	wrapped, err := SandboxArgv([]string{"claude"}, root, "darwin", true, 123)
	require.NoError(t, err)
	require.Contains(t, wrapped[2], `(subpath "/private/tmp/claude-123")`)
	require.Contains(t, wrapped[2], `(regex #"^/private/tmp/claude-[0-9a-f]+-cwd$")`)
	if _, err := ProviderPrompt(root, "prompt", "codex", ""); codeOf(err) != "FileNotFoundError" {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "app", "provider_tips")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tip := range []string{"first\r\nsecond", "changed", ""} {
		if err := os.WriteFile(filepath.Join(dir, "codex.txt"), []byte(tip), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := ProviderPrompt(root, "prompt", "codex", "")
		want := "prompt"
		if tip != "" {
			want += "\n\n" + strings.ReplaceAll(tip, "\r\n", "\n")
		}
		if err != nil || got != want {
			t.Fatalf("%q %v", got, err)
		}
	}
}

func TestRejectedStartCallbackStopsOwnedGroup(t *testing.T) {
	o := modelOptions(t, "sleep")
	sentinel := errors.New("execution ownership changed")
	pid := 0
	o.OnStarted = func(process, group int) error {
		if process != group {
			t.Error("model lacks its own group")
		}
		pid = group
		return sentinel
	}
	_, err := new(Runner).Run(o)
	if !errors.Is(err, sentinel) || pid <= 0 {
		t.Fatalf("pid=%d error=%v", pid, err)
	}
	if err := syscall.Kill(-pid, 0); err == nil || err == syscall.EPERM {
		t.Fatal("rejected model group remains alive")
	}
}

// Error literals replace app.review_process.run_cli timeout/cancellation outcomes.
func TestShortDeadlineAndSignals(t *testing.T) {
	for _, name := range []string{"review-stream-deadline", "review-signal-sigterm-lens", "review-signal-sigint-lens", "review-manager-term"} {
		t.Run(name, func(t *testing.T) {
			o := modelOptions(t, "ignore-term")
			var cancelled atomic.Bool
			o.Cancelled = cancelled.Load
			signalNumber := syscall.SIGTERM
			if name == "review-signal-sigint-lens" {
				signalNumber = syscall.SIGINT
			}
			signals := make(chan os.Signal, 1)
			if name != "review-stream-deadline" {
				signal.Notify(signals, signalNumber)
				defer signal.Stop(signals)
				o.OnEvent = func(*pyjson.Object) error {
					if err := syscall.Kill(os.Getpid(), signalNumber); err != nil {
						return err
					}
					select {
					case <-signals:
						cancelled.Store(true)
					case <-time.After(time.Second):
						t.Error("signal was not delivered")
					}
					return nil
				}
			} else {
				o.Deadline = time.Now().Add(100 * time.Millisecond)
			}
			started := time.Now()
			_, err := new(Runner).Run(o)
			want := "cancelled"
			if name == "review-stream-deadline" {
				want = "deadline_exceeded"
			}
			if codeOf(err) != want {
				t.Fatalf("want %s: %v", want, err)
			}
			// 20x the deadline and 50x the injected grace, including subprocess startup.
			if time.Since(started) > 2*time.Second {
				t.Fatal("waited through production timeout/grace")
			}
		})
	}
}
func TestExistingLogRefused(t *testing.T) {
	o := modelOptions(t, "clean")
	if err := os.MkdirAll(o.LogDir, 0700); err != nil {
		t.Fatal(err)
	}
	_, err := new(Runner).Run(o)
	if codeOf(err) != "FileExistsError" {
		t.Fatal(err)
	}
}

func TestRunnerLogPathReplacement(t *testing.T) {
	for _, attack := range []string{"directory", "symlink", "fifo", "regular", "parent"} {
		t.Run(attack, func(t *testing.T) {
			o := modelOptions(t, "clean")
			outside := t.TempDir()
			sentinel := filepath.Join(outside, "stdout.jsonl")
			const contents = "keep existing contents"
			require.NoError(t, os.WriteFile(sentinel, []byte(contents), 0600))
			moved := filepath.Join(o.Worktree, "original-logs")
			if attack == "parent" {
				parent := filepath.Join(o.Worktree, "replaced-parent")
				require.NoError(t, os.Symlink(outside, parent))
				o.LogDir = filepath.Join(parent, "logs")
			}
			lookup := o.LookupEnv
			replaced := false
			o.LookupEnv = func(key string) (string, bool) {
				if key != "PATH" || replaced {
					return lookup(key)
				}
				replaced = true
				target := filepath.Join(o.LogDir, "stdout.jsonl")
				switch attack {
				case "directory":
					require.NoError(t, os.Rename(o.LogDir, moved))
					require.NoError(t, os.Symlink(outside, o.LogDir))
				case "symlink":
					require.NoError(t, os.Symlink(sentinel, target))
				case "fifo":
					require.NoError(t, unix.Mkfifo(target, 0600))
				case "regular":
					require.NoError(t, os.WriteFile(target, []byte(contents), 0600))
				}
				return lookup(key)
			}
			_, err := new(Runner).Run(o)
			switch attack {
			case "directory":
				require.NoError(t, err)
				require.FileExists(t, filepath.Join(moved, "stdout.jsonl"))
				require.FileExists(t, filepath.Join(moved, "stderr.log"))
			case "parent":
				require.Error(t, err)
				require.NoDirExists(t, filepath.Join(outside, "logs"))
			default:
				require.Equal(t, "FileExistsError", codeOf(err))
				if attack == "regular" {
					raw, err := os.ReadFile(filepath.Join(o.LogDir, "stdout.jsonl"))
					require.NoError(t, err)
					require.Equal(t, contents, string(raw))
				}
			}
			got, err := os.ReadFile(sentinel)
			require.NoError(t, err)
			require.Equal(t, contents, string(got))
		})
	}
}

func TestClaudeResultErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		status, exit int
		want         string
	}{
		{401, 1, "provider_sign_in_failed"},
		{401, 0, "provider_sign_in_failed"},
		{500, 1, "nonzero_exit"},
		{500, 0, "provider_failure"},
	} {
		t.Run(fmt.Sprintf("%d/exit%d", tc.status, tc.exit), func(t *testing.T) {
			parser := eventResult{engine: "claude"}
			_, err := parser.accept(fmt.Appendf(nil, `{"type":"result","is_error":true,"subtype":"error_during_execution","api_error_status":%d}`, tc.status))
			require.NoError(t, err)
			_, err = parser.finish(tc.exit)
			require.Equal(t, tc.want, codeOf(err))
		})
	}
}
