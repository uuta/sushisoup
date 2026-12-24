package reviewprocess

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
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
