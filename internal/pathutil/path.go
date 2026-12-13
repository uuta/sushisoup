// Package pathutil preserves Python path semantics at the launcher boundary.
package pathutil

import (
	"os"
	"path/filepath"
	"strings"
)

// RealPath resolves symlinks component by component, before .., and permits
// missing tails, matching os.path.realpath rather than filepath.EvalSymlinks.
func RealPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cwd, e := os.Getwd()
		if e != nil {
			return "", e
		}
		path = cwd + string(os.PathSeparator) + path
	}
	resolved, _ := joinRealPath("/", path, map[string]*string{})
	return filepath.Clean(resolved), nil
}

// Cache resolved links and detect links still being resolved, as Python's
// non-strict _joinrealpath does. A loop leaves the remaining path unresolved.
func joinRealPath(base, rest string, seen map[string]*string) (string, bool) {
	if filepath.IsAbs(rest) {
		base = string(os.PathSeparator)
	}
	for rest != "" {
		var part string
		part, rest, _ = strings.Cut(rest, string(os.PathSeparator))
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			base = filepath.Dir(base)
			continue
		}
		next := filepath.Join(base, part)
		info, err := os.Lstat(next)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			base = next
			continue
		}
		if resolved, exists := seen[next]; exists {
			if resolved == nil {
				return filepath.Join(next, rest), false
			}
			base = *resolved
			continue
		}
		target, err := os.Readlink(next)
		if err != nil {
			base = next
			continue
		}
		seen[next] = nil
		resolved, ok := joinRealPath(base, target, seen)
		if !ok {
			return filepath.Join(resolved, rest), false
		}
		seen[next] = &resolved
		base = resolved
	}
	return base, true
}

// Pathlib removes repeated separators and dot components, retaining dot-dot.
func Pathlib(path string) string {
	parts := []string{}
	for _, p := range strings.Split(path, "/") {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	out := strings.Join(parts, "/")
	if strings.HasPrefix(path, "/") {
		out = "/" + out
		if strings.HasPrefix(path, "//") && !strings.HasPrefix(path, "///") {
			out = "/" + out
		}
	}
	if out == "" {
		return "."
	}
	return out
}

// Join and Parent retain dot-dot components until the filesystem resolves
// symlinks, just as pathlib does. filepath.Join/Dir would clean them too early.
func Join(base string, names ...string) string {
	for _, name := range names {
		if base == "" || filepath.IsAbs(name) {
			base = name
		} else {
			base += "/" + name
		}
	}
	return Pathlib(base)
}
func Parent(path string) string {
	path = Pathlib(path)
	if path == "/" || path == "//" {
		return path
	}
	at := strings.LastIndexByte(path, '/')
	if at < 0 {
		return "."
	}
	if at == 0 {
		return "/"
	}
	if at == 1 && strings.HasPrefix(path, "//") {
		return "//"
	}
	return path[:at]
}

// Abspath normalizes a path without resolving symlinks.
func Abspath(path string, cwd func() (string, error)) (string, error) {
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	dir, err := cwd()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, path), nil
}
