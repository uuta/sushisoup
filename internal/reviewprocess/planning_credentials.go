package reviewprocess

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

// Mask other providers' state directories and the resolved targets of login
// files that can be symlinked outside those directories.
func (o Options) competitionCredentialPaths() (dirs, files []string, err error) {
	if !o.PlanningCompetition {
		return nil, nil, nil
	}
	home, present := o.LookupEnv("HOME")
	home, err = runtimeenv.PythonHome(home, present, runtimeenv.AccountHome)
	if err != nil {
		return nil, nil, err
	}
	home = pathutil.Join(o.Worktree, home)
	add := func(dir, credential string) {
		dirs = append(dirs, dir)
		files = append(files, pathutil.Join(dir, credential))
	}
	if o.Engine != "codex" {
		add(filepath.Join(home, ".codex"), "auth.json")
		if config, _ := o.LookupEnv("CODEX_HOME"); config != "" {
			add(pathutil.Join(o.Worktree, config), "auth.json")
		}
	}
	if o.Engine != "claude" {
		add(filepath.Join(home, ".claude"), ".credentials.json")
		files = append(files, filepath.Join(home, ".claude.json"))
		if config, _ := o.LookupEnv("CLAUDE_CONFIG_DIR"); config != "" {
			add(pathutil.Join(o.Worktree, config), ".credentials.json")
			if !filepath.IsAbs(config) {
				// Linux Claude cleans the relative path from its resolved worktree.
				wt, err := sandboxMountSource(o.Worktree, true)
				if err != nil {
					return nil, nil, err
				}
				add(filepath.Join(wt, config), ".credentials.json")
			}
		}
	}
	if o.Engine != "agy" {
		add(filepath.Join(home, ".gemini"), "oauth_creds.json")
	}
	if o.Engine != "sakana" {
		add(filepath.Join(home, ".sakana"), "credentials.json")
		if o.SakanaHome != nil {
			if owner, err := o.SakanaHome(); err == nil {
				add(pathutil.Join(owner, ".sakana"), "credentials.json")
			}
		}
	}
	if o.Engine != "opencode" {
		dirs = append(dirs, opencodeDirectories(home)...)
		dirs = append(dirs, filepath.Join(home, ".config/opencode"))
		files = append(files, filepath.Join(home, ".local/share/opencode/auth.json"))
		for _, key := range []string{"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
			if base, _ := o.LookupEnv(key); base != "" {
				dir := pathutil.Join(o.Worktree, base, "opencode")
				dirs = append(dirs, dir)
				if key == "XDG_DATA_HOME" {
					files = append(files, pathutil.Join(dir, "auth.json"))
				}
			}
		}
	}

	resolve := func(paths []string) ([]string, error) {
		for i, path := range paths {
			resolved, err := pathutil.RealPath(path)
			if err != nil || resolved == "/" {
				return nil, errors.New("cannot resolve planning credential path")
			}
			paths[i] = resolved
		}
		slices.Sort(paths)
		return slices.Compact(paths), nil
	}
	dirs, err = resolve(dirs)
	if err != nil {
		return nil, nil, err
	}
	files, err = resolve(files)
	return dirs, files, err
}

// Both macOS launchers apply the same provider masks.
func (o Options) maskCompetitionCredentials(profile string) (string, error) {
	dirs, files, err := o.competitionCredentialPaths()
	if err != nil {
		return "", err
	}
	for _, group := range []struct {
		paths []string
		rule  string
	}{{dirs, "subpath"}, {files, "literal"}} {
		for _, path := range group.paths {
			quoted, err := pyjson.Encode(path, pyjson.ASCII)
			if err != nil {
				return "", err
			}
			profile += fmt.Sprintf("(deny file-read* (%s %s))", group.rule, quoted)
		}
	}
	return profile, nil
}

func pinCredentialDirectories(paths []string) (dirs []*os.File, err error) {
	for _, path := range paths {
		dir, err := openSandboxMountSource(path, true)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return dirs, err
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

func credentialDirectoryMasks(dirs []*os.File, mounts map[string]hostMount) (paths []string, err error) {
	for _, dir := range dirs {
		path, err := descriptorPath(dir)
		if err != nil || path == "/" {
			return nil, errors.New("cannot locate planning credential directory")
		}
		paths = append(paths, path)
		if len(mounts) != 0 {
			location, err := mountFileLocation(dir, path, mounts)
			if err != nil {
				return nil, err
			}
			aliases, files, err := hostTmpMountAliases(map[mountFilePath]struct{}{location: {}}, mounts)
			if err != nil || len(files) != 0 {
				// A separately bind-mounted file in a hidden credential
				// directory must not remain readable.
				return nil, errors.New("cannot mask planning credential directory aliases")
			}
			paths = append(paths, aliases...)
		}
	}
	return paths, nil
}

func mergeDirectoryMasks(existing, extra []string) []string {
	paths := append(slices.Clone(existing), extra...)
	slices.Sort(paths)
	merged := paths[:0]
	for _, path := range paths {
		if !slices.ContainsFunc(merged, func(parent string) bool { return inside(parent, path) }) {
			merged = append(merged, path)
		}
	}
	return merged
}

func credentialDirectoriesCurrent(paths []string, dirs []*os.File) bool {
	current, err := pinCredentialDirectories(paths)
	defer func() {
		for _, f := range current {
			f.Close()
		}
	}()
	if err != nil || len(current) != len(dirs) {
		return false
	}
	for i, file := range current {
		now, err := file.Stat()
		before, beforeErr := dirs[i].Stat()
		if err != nil || beforeErr != nil || file.Name() != dirs[i].Name() || !os.SameFile(now, before) {
			return false
		}
	}
	return true
}
