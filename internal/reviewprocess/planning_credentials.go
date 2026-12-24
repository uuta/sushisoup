package reviewprocess

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

// Keep other providers' login state out of Codex's command sandbox. Mask the
// provider directories and the resolved targets of known login files, which
// can be symlinked out of those directories.
func (o Options) competitionCredentialPaths() (dirs, files []string, err error) {
	if !o.PlanningCompetition || o.Engine != "codex" {
		return nil, nil, nil
	}
	home, present := o.LookupEnv("HOME")
	home, err = runtimeenv.PythonHome(home, present, runtimeenv.AccountHome)
	if err != nil {
		return nil, nil, err
	}
	home = pathutil.Join(o.Worktree, home)
	claude, _ := o.LookupEnv("CLAUDE_CONFIG_DIR")
	claudeDefault := filepath.Join(home, ".claude")
	sakana := filepath.Join(home, ".sakana")
	gemini := filepath.Join(home, ".gemini")
	dirs = append(opencodeDirectories(home), filepath.Join(home, ".config/opencode"), claudeDefault, sakana, gemini)
	files = []string{
		filepath.Join(home, ".local/share/opencode/auth.json"), filepath.Join(home, ".claude.json"),
		filepath.Join(claudeDefault, ".credentials.json"), filepath.Join(sakana, "credentials.json"),
		filepath.Join(gemini, "oauth_creds.json"),
	}
	if claude != "" {
		custom := pathutil.Join(o.Worktree, claude)
		dirs = append(dirs, custom)
		files = append(files, pathutil.Join(custom, ".credentials.json"))
		if !filepath.IsAbs(claude) {
			// Linux Claude anchors relative config paths at the resolved
			// worktree and cleans them before opening the configured directory.
			wt, err := sandboxMountSource(o.Worktree, true)
			if err != nil {
				return nil, nil, err
			}
			config := filepath.Join(wt, claude)
			dirs = append(dirs, config)
			files = append(files, filepath.Join(config, ".credentials.json"))
		}
	}
	if o.SakanaHome != nil {
		if owner, err := o.SakanaHome(); err == nil {
			dirs = append(dirs, pathutil.Join(owner, ".sakana"))
			files = append(files, pathutil.Join(owner, ".sakana/credentials.json"))
		}
	}
	for _, key := range []string{"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		if base, _ := o.LookupEnv(key); base != "" {
			dir := pathutil.Join(o.Worktree, base, "opencode")
			dirs = append(dirs, dir)
			if key == "XDG_DATA_HOME" {
				files = append(files, pathutil.Join(dir, "auth.json"))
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
