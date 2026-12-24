package reviewprocess

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

// planningArgv constrains model-directed tools separately from the API
// connection the trusted provider uses to request its structured response.
func planningArgv(argv []string, engine string) ([]string, error) {
	switch engine {
	case "codex":
		mode := slices.Index(argv, "-s")
		if mode < 0 || mode+1 >= len(argv) || argv[mode+1] != "read-only" || argv[len(argv)-1] != "-" {
			return nil, sandboxUnavailable(engine)
		}
		flags := []string{"--ignore-rules", "-c", `approval_policy="never"`, "-c", `web_search="disabled"`,
			"-c", "features.apps=false", "-c", "features.plugins=false", "-c", "features.hooks=false"}
		argv = slices.Insert(argv, len(argv)-1, flags...)
	case "claude":
		tools := slices.Index(argv, "--tools")
		settings := slices.Index(argv, "--disable-slash-commands")
		if tools < 0 || settings <= tools {
			return nil, sandboxUnavailable(engine)
		}
		argv = slices.Replace(argv, tools, settings, "--tools", "Read,Grep,Glob", "--allowedTools", "Read", "Grep", "Glob")
		argv = append(argv, "--setting-sources", "")
	case "agy":
		if len(argv) < 2 || argv[len(argv)-2] != "--settings" {
			return nil, sandboxUnavailable(engine)
		}
		argv[len(argv)-1] = agyPlanningSettings
	}
	return argv, nil
}

const agyPlanningSettings = `{"agentMode":"","enableTerminalSandbox":false,"toolPermission":"request-review","artifactReviewPolicy":"always-proceed","notifications":false,"showFeedbackSurvey":false,"historySize":0,"permissions":{"allow":["read_file(*)"],"deny":["command(*)","write_file(*)","read_url(*)","execute_url(*)","download_url(*)","mcp(*)"]}}`

func opencodeConfig(planning bool) string {
	if planning {
		return `{"update":"disable","agents":{"sushisoup-review":{"mode":"primary","permissions":[
 {"action":"*","resource":"*","effect":"deny"},
 {"action":"read","resource":"*","effect":"allow"},
 {"action":"grep","resource":"*","effect":"allow"},
 {"action":"glob","resource":"*","effect":"allow"}
]}}}`
	}
	return opencodeReviewConfig
}

func planningCredentialFiles(o Options, home string) []string {
	config, _ := o.LookupEnv("XDG_CONFIG_HOME")
	if config == "" {
		config = pathutil.Join(home, ".config")
	}
	ghConfig, _ := o.LookupEnv("GH_CONFIG_DIR")
	if ghConfig == "" {
		ghConfig = pathutil.Join(config, "gh")
	}
	pgPassfile, _ := o.LookupEnv("PGPASSFILE")
	pgServicefile, _ := o.LookupEnv("PGSERVICEFILE")
	return []string{
		pathutil.Join(ghConfig, "hosts.yml"),
		pathutil.Join(home, ".config/gh/hosts.yml"),
		pathutil.Join(home, ".git-credentials"),
		pathutil.Join(config, "git/credentials"),
		pathutil.Join(home, ".config/git/credentials"),
		pathutil.Join(home, ".netrc"),
		pathutil.Join(home, ".pgpass"),
		pathutil.Join(home, ".pg_service.conf"),
		pgPassfile, pgServicefile,
	}
}

func protectPlanningProfile(o Options, profile string) (string, error) {
	protected, err := linkedGitDirs(o.Worktree)
	if err != nil {
		return "", fileError(err)
	}
	var rules strings.Builder
	rules.WriteString(profile)
	for _, dir := range append(protected, o.Worktree) {
		resolved, err := pathutil.RealPath(dir)
		if err != nil {
			return "", fileError(err)
		}
		quoted, err := pyjson.Encode(resolved, pyjson.ASCII)
		if err != nil {
			return "", fileError(err)
		}
		rules.WriteString("(deny file-write* (subpath " + string(quoted) + "))")
	}

	home, hasHome := o.LookupEnv("HOME")
	explicitEnv, _ := o.LookupEnv(runtimeenv.FileKey)
	files, err := runtimeEnvCandidates(o, home, hasHome, explicitEnv)
	if err != nil {
		return "", fileError(err)
	}
	if o.RuntimeEnvFile != nil {
		pinned, err := pinLoadedRuntimeEnv(o.RuntimeEnvFile)
		if err != nil {
			return "", sandboxUnavailable(o.Engine)
		}
		defer pinned.Close()
		files = append(files, o.RuntimeEnvFile.Path)
	}
	for _, file := range files {
		if info, err := os.Stat(file); err == nil {
			if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return "", sandboxUnavailable(o.Engine)
			}
		} else if !os.IsNotExist(err) {
			return "", fileError(err)
		}
		quoted, err := pyjson.Encode(filepath.Clean(file), pyjson.ASCII)
		if err != nil {
			return "", fileError(err)
		}
		rules.WriteString("(deny file-read* (literal " + string(quoted) + "))")
	}
	return rules.String(), nil
}
