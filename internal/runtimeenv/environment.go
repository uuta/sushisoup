// Package runtimeenv resolves runner configuration without changing the process environment.
package runtimeenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pathutil"
)

const FileKey = "SUSHISOUP_ENV_FILE"

type Environment struct {
	process, file  map[string]string
	loadedFile     *FileIdentity
	cwd            func() (string, error)
	accountHome    func() (string, error)
	commandContext context.Context
}

// FileIdentity identifies the opened configuration file without retaining its descriptor.
// An empty path means the file was read but its live pathname could not be verified.
type FileIdentity struct {
	Path string
	Info os.FileInfo
}

func (e Environment) LoadedFile() *FileIdentity {
	if e.loadedFile == nil {
		return nil
	}
	identity := *e.loadedFile
	return &identity
}

type Loader func() (Environment, error)

// Configure runs at the command's boundary between argument validation and execution.
func Configure[T any](load Loader, stderr io.Writer, factory func(Environment) T) func() (T, bool) {
	return func() (T, bool) {
		env, err := load()
		if err != nil {
			fmt.Fprintln(stderr, err)
			var zero T
			return zero, false
		}
		return factory(env), true
	}
}

func Load() (Environment, error) {
	return Resolve(os.Getwd, os.Environ(), AccountHome)
}

func AccountHome() (string, error) {
	account, err := user.Current()
	if err != nil {
		return "", err
	}
	return account.HomeDir, nil
}

// PythonHome preserves Path.home semantics for empty and relative HOME.
func PythonHome(value string, present bool, accountHome func() (string, error)) (string, error) {
	switch {
	case value != "":
		return pathutil.Pathlib(value), nil
	case present:
		return "/", nil
	default:
		return accountHome()
	}
}

func Resolve(cwd func() (string, error), process []string, accountHome func() (string, error)) (Environment, error) {
	dir, cwdErr := cwd()
	env := Environment{process: make(map[string]string), cwd: func() (string, error) { return dir, cwdErr }, accountHome: accountHome}
	for _, entry := range process {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env.process[key] = value
		}
	}
	path, explicit := env.process[FileKey]
	if explicit && path == "" {
		return env, nil
	}
	if explicit {
		var err error
		path, err = pathutil.Abspath(path, env.cwd)
		if err != nil {
			return env, fmt.Errorf("env file %q: %w", env.process[FileKey], err)
		}
		env.process[FileKey] = path
	}
	home, hasHome := env.process["HOME"]
	resolveHome := func() (string, error) { return PythonHome(home, hasHome, accountHome) }
	var f *os.File
	var err error
	if !explicit {
		value, err := resolveHome()
		if err != nil {
			return env, err
		}
		if !filepath.IsAbs(value) {
			if cwdErr != nil {
				return env, fmt.Errorf("resolve default env file: %w", cwdErr)
			}
			value = pathutil.Join(dir, value)
		}
		// A writable ancestor could replace env and redirect Herdr to an
		// attacker-controlled config even if the original env was mode 0600.
		conf, err := pathutil.OpenTrustedDirectory(value, ".config/sushisoup")
		if errors.Is(err, os.ErrNotExist) {
			return env, nil
		}
		if err != nil {
			return env, err
		}
		defer conf.Close()
		private, err := pathutil.OpenPrivateFile(conf, "env")
		if errors.Is(err, os.ErrNotExist) {
			return env, nil
		}
		if err != nil {
			return env, err
		}
		f = private
	} else {
		f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return env, fmt.Errorf("env file %q: %w", path, err)
		}
	}
	defer f.Close()
	values, err := read(f, resolveHome)
	if err == nil {
		env.loadedFile = openedFileIdentity(f)
	}
	env.file = values
	return env, err
}

func openedFileIdentity(f *os.File) *FileIdentity {
	info, err := f.Stat()
	identity := &FileIdentity{Info: info}
	if err != nil {
		return identity
	}
	var path string
	if runtime.GOOS == "linux" {
		path, err = os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(f.Fd()), 10))
	} else {
		path, err = pathutil.RealPath(f.Name())
	}
	if err == nil && filepath.IsAbs(path) {
		if live, err := os.Lstat(path); err == nil && os.SameFile(live, info) {
			identity.Path = path
		}
	}
	return identity
}

// WithCommandContext scopes CLI cancellation without changing resolved values
// or canceling the DB sessions that fence in-flight writes.
func (e Environment) WithCommandContext(ctx context.Context) Environment {
	e.commandContext = ctx
	return e
}

func (e Environment) CommandContext() context.Context {
	if e.commandContext == nil {
		return context.Background()
	}
	return e.commandContext
}

func (e Environment) Lookup(key string) (string, bool) {
	if value, present := e.process[key]; present || key == FileKey {
		return value, present
	}
	value, present := e.file[key]
	return value, present
}

func (e Environment) Get(key string) string {
	value, _ := e.Lookup(key)
	return value
}

func (e Environment) Home() (string, error) {
	value, present := e.Lookup("HOME")
	return PythonHome(value, present, e.accountHome)
}

// SakanaHome anchors a relative HOME in the owner's OS account home so model
// settings and the services agree even when started from different directories.
// Keep path components intact for discovery and sandbox filesystem resolution.
func (e Environment) SakanaHome() (string, error) {
	value, present := e.Lookup("HOME")
	if present && value == "" {
		return "", errors.New("Sakana HOME is empty")
	}
	if filepath.IsAbs(value) {
		return value, nil
	}
	home, err := e.accountHome()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(home) {
		return "", errors.New("Sakana home is unavailable")
	}
	return pathutil.Join(home, value), nil
}

func (e Environment) Binary() (string, error) {
	binary := e.Get("SUSHISOUP_BIN")
	if binary == "" {
		var err error
		binary, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	return pathutil.Abspath(binary, e.cwd)
}

var childFileKeys = []string{"HERDR_CONFIG_PATH", "SUSHISOUP_HERDR_SESSION", "SUSHISOUP_HERDR_SERVER_MODE", "SUSHISOUP_BIN", "SUSHISOUP_SOURCE_CHECKOUT", "PATH", "TMPDIR", "GH_HOST", "GH_CONFIG_DIR"}

// IsChildFileKey reports whether a file-backed value can enter a child environment.
func IsChildFileKey(key string) bool {
	return slices.Contains(childFileKeys, key)
}

func (e Environment) ChildLookup(key string) (string, bool) {
	if value, present := e.process[key]; present {
		return value, true
	}
	if IsChildFileKey(key) {
		value, present := e.file[key]
		return value, present
	}
	return "", false
}

// Child only forwards file settings explicitly used for external command operation.
func (e Environment) Child() []string {
	result := make([]string, 0, len(e.process)+len(childFileKeys))
	for key, value := range e.process {
		result = append(result, key+"="+value)
	}
	for _, key := range childFileKeys {
		_, inherited := e.process[key]
		value, present := e.file[key]
		if present && !inherited {
			result = append(result, key+"="+value)
		}
	}
	return result
}

func read(f *os.File, home func() (string, error)) (map[string]string, error) {
	wrap := func(err error) error { return fmt.Errorf("env file %q: %w", f.Name(), err) }
	info, err := f.Stat()
	if err != nil {
		return nil, wrap(err)
	}
	if !info.Mode().IsRegular() {
		return nil, wrap(errors.New("expected a regular file"))
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, wrap(errors.New("group or other permissions are set; run chmod 600 on the file"))
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, wrap(err)
	}
	values := make(map[string]string)
	for i, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimLeftFunc(strings.TrimSuffix(rawLine, "\r"), unicode.IsSpace)
		if !utf8.ValidString(rawLine) || strings.ContainsRune(rawLine, 0) {
			return nil, wrap(fmt.Errorf("invalid assignment at line %d", i+1))
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, found := strings.CutPrefix(line, "export"); found {
			if trimmed := strings.TrimLeftFunc(rest, unicode.IsSpace); trimmed != rest {
				line = trimmed
			}
		}
		key, value, assignment := strings.Cut(line, "=")
		if assignment && validKey.MatchString(key) {
			if parsed, ok := parseValue(value, home); ok {
				values[key] = parsed
				continue
			}
		}
		return nil, wrap(fmt.Errorf("invalid assignment at line %d", i+1))
	}
	return values, nil
}

var validKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var keyPrefix = regexp.MustCompile(`^[A-Za-z0-9_]+`)

func parseValue(value string, home func() (string, error)) (string, bool) {
	if value == "" {
		return "", true
	}
	switch value[0] {
	case '\'':
		text, rest, closed := strings.Cut(value[1:], "'")
		return text, closed && strings.TrimSpace(rest) == ""
	case '"':
		return parseDouble(value[1:], home)
	default:
		return value, strings.IndexFunc(value, func(r rune) bool {
			return unicode.IsSpace(r) || strings.ContainsRune("'\"$`", r)
		}) < 0
	}
}

func parseDouble(value string, home func() (string, error)) (string, bool) {
	var result strings.Builder
	for len(value) > 0 {
		c := value[0]
		value = value[1:]
		switch c {
		case '"':
			return result.String(), strings.TrimSpace(value) == ""
		case '\\':
			if len(value) == 0 || (value[0] != '"' && value[0] != '\\') {
				return "", false
			}
			result.WriteByte(value[0])
			value = value[1:]
		case '$':
			token := keyPrefix.FindString(value)
			if strings.HasPrefix(value, "{HOME}") {
				token = "{HOME}"
			}
			if token != "HOME" && token != "{HOME}" {
				return "", false
			}
			dir, err := home()
			if err != nil {
				return "", false
			}
			result.WriteString(dir)
			value = value[len(token):]
		case '`', '\r':
			return "", false
		default:
			result.WriteByte(c)
		}
	}
	return "", false
}
