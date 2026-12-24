package reviewprocess

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

// The verified outer OS sandbox owns filesystem confinement for competition.
// Its Linux namespace disables creation of nested user namespaces.
func competitionCodexArgs(argv []string) []string {
	for i, arg := range argv {
		if arg == "-s" && i+1 < len(argv) && argv[i+1] == "read-only" {
			argv = slices.Delete(argv, i, i+2)
			break
		}
	}
	return slices.Insert(argv, len(argv)-1, "--dangerously-bypass-approvals-and-sandbox",
		"-c", "mcp_servers={}", "-c", "features.apps=false", "-c", "features.plugins=false",
		"-c", "features.multi_agent=false", "-c", "features.browser_use=false",
		"-c", "features.in_app_browser=false", "-c", "features.image_generation=false",
		"-c", `web_search="disabled"`)
}

func competitionScratch(worktree, prefix string) (string, error) {
	parent, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return "", err
	}
	if inside(root, parent) {
		return "", errors.New("planner scratch must be outside the worktree")
	}
	return os.MkdirTemp(parent, prefix)
}

// Only login state is carried into each invocation. Session and log data
// stay in private scratch and disappear before the next candidate starts.
func competitionLogin(o Options) (string, []byte, error) {
	if !o.PlanningCompetition {
		return "", nil, nil
	}
	home, _ := o.LookupEnv("HOME")
	var base, source, dest string
	switch o.Engine {
	case "codex":
		base, _ = o.LookupEnv("CODEX_HOME")
		if base == "" {
			base = filepath.Join(home, ".codex")
		}
		source, dest = "auth.json", "codex/auth.json"
	case "opencode":
		base, _ = o.LookupEnv("XDG_DATA_HOME")
		if base == "" {
			base = filepath.Join(home, ".local", "share")
		}
		source, dest = "opencode/auth.json", "data/opencode/auth.json"
	default:
		return "", nil, nil
	}
	if !filepath.IsAbs(base) {
		return "", nil, sandboxUnavailable(o.Engine)
	}
	raw, err := ReadArtifact(filepath.Join(base, source))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, sandboxUnavailable(o.Engine)
	}
	return dest, raw, nil
}

func stageCompetitionLogin(scratch, name string, login []byte) error {
	dest := filepath.Join(scratch, name)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	return os.WriteFile(dest, login, 0600)
}

func anonymousCompetitionLogin(login []byte) (*os.File, error) {
	file, err := os.CreateTemp("/tmp", "sushisoup-planner-login-")
	if err != nil {
		return nil, err
	}
	if err = os.Remove(file.Name()); err == nil {
		_, err = file.Write(login)
		if err == nil {
			_, err = file.Seek(0, 0)
		}
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// Codex uses the outer sandbox in competition. Cover provider state at both
// standard and configured locations, while leaving its staged login in scratch.
func codexCompetitionPrivatePaths(o Options) (directories, files []string, err error) {
	if !o.PlanningCompetition || o.Engine != "codex" {
		return nil, nil, nil
	}
	home, hasHome := o.LookupEnv("HOME")
	home, err = runtimeenv.PythonHome(home, hasHome, runtimeenv.AccountHome)
	if err != nil || !filepath.IsAbs(home) {
		return nil, nil, sandboxUnavailable(o.Engine)
	}
	roots := []string{
		filepath.Join(home, ".codex"), filepath.Join(home, ".claude"), filepath.Join(home, ".gemini"),
		filepath.Join(home, ".sakana"), filepath.Join(home, ".local/share/opencode"),
		filepath.Join(home, ".config/opencode"), filepath.Join(home, ".config/antigravity"),
	}
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "XDG_DATA_HOME", "XDG_CONFIG_HOME"} {
		root, _ := o.LookupEnv(key)
		if root == "" {
			continue
		}
		if !filepath.IsAbs(root) {
			return nil, nil, sandboxUnavailable(o.Engine)
		}
		if key == "XDG_DATA_HOME" || key == "XDG_CONFIG_HOME" {
			root = filepath.Join(root, "opencode")
		}
		roots = append(roots, root)
	}
	if o.SakanaHome != nil {
		ownerHome, err := o.SakanaHome()
		if err != nil {
			return nil, nil, err
		}
		if !filepath.IsAbs(ownerHome) {
			return nil, nil, sandboxUnavailable(o.Engine)
		}
		roots = append(roots, filepath.Join(ownerHome, ".sakana"))
	}

	files = append(files, filepath.Join(home, ".claude.json"))
	for _, root := range roots {
		resolved, err := pathutil.RealPath(root)
		if err != nil || inside(resolved, o.Worktree) {
			return nil, nil, sandboxUnavailable(o.Engine)
		}
		directories = append(directories, root, resolved)
		// A login symlink may lead outside its provider directory.
		for _, name := range []string{"auth.json", ".credentials.json", "oauth_creds.json"} {
			path := filepath.Join(root, name)
			info, err := os.Lstat(path)
			switch {
			case errors.Is(err, os.ErrNotExist):
			case err != nil:
				return nil, nil, err
			case info.Mode()&os.ModeSymlink != 0:
				target, err := pathutil.RealPath(path)
				if err != nil {
					return nil, nil, err
				}
				files = append(files, target)
			}
		}
	}
	slices.Sort(directories)
	return slices.Compact(directories), files, nil
}
