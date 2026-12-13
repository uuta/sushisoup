package launchd_test

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type element struct {
	XMLName  xml.Name
	Text     string    `xml:",chardata"`
	Children []element `xml:",any"`
}

func TestRunnerPlists(t *testing.T) {
	files, err := filepath.Glob("*.plist")
	require.NoError(t, err)
	require.Len(t, files, 8)
	for _, path := range files {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var plist element
			require.NoError(t, xml.Unmarshal(data, &plist))
			dict := plist.Children[0].Children
			values := make(map[string]string)
			var argv []string
			for i := 0; i < len(dict); i += 2 {
				values[dict[i].Text] = dict[i+1].Text
				if dict[i].Text == "Program" {
					t.Fatal("Program overrides the shell wrapper")
				}
				if dict[i].Text == "ProgramArguments" {
					for _, arg := range dict[i+1].Children {
						argv = append(argv, arg.Text)
					}
				}
			}
			require.Len(t, argv, 3)
			require.Equal(t, []string{"/bin/zsh", "-lc"}, argv[:2])
			for _, secret := range []string{"SUSHISOUP_DATABASE_URL</key>", "SUSHISOUP_SLACK_WEBHOOK_URL</key>", "postgresql://", "hooks.slack.com/services/"} {
				require.NotContains(t, string(data), secret)
			}
			require.True(t, strings.HasPrefix(path, "local.sushisoup."))
			require.Equal(t, strings.TrimSuffix(path, ".plist"), values["Label"])
			job := strings.TrimSuffix(strings.TrimPrefix(path, "local.sushisoup."), ".plist")
			logPath := "/Users/your-name/Library/Logs/sushisoup-" + job + ".log"
			require.Equal(t, logPath, values["StandardOutPath"])
			require.Equal(t, logPath, values["StandardErrorPath"])
			prefix := `exec "$HOME/.local/share/sushisoup/bin/sushisoup" `
			const configPath = `"$HOME/.config/sushisoup/repositories.yml"`
			args := []string{job}
			switch job {
			case "launcher":
				args = append(args, "--config", configPath)
			case "herdr-server":
			case "review-service":
				args = append(args, "serve")
			default:
				args = append(args, "--config", configPath, "--once")
			}
			require.Equal(t, prefix+strings.Join(args, " "), argv[2])
			require.NotContains(t, string(data), "WorkingDirectory")
			require.NotContains(t, string(data), ".u_agents_env.zsh")
			require.NotContains(t, string(data), "app/state")
			zsh, err := exec.LookPath("zsh")
			if err != nil {
				t.Skip("shell execution requires zsh")
			}
			home := filepath.Join(t.TempDir(), "runner home")
			bin := filepath.Join(home, ".local/share/sushisoup/bin")
			require.NoError(t, os.MkdirAll(bin, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(home, ".u_agents_env.zsh"), []byte("exit 77\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "sushisoup"), []byte("#!/bin/sh\n[ -z \"$SUSHISOUP_DATABASE_URL\" ] || exit 76\nprintf '%s\\n' \"$@\"\nexit 23\n"), 0700))
			cmd := exec.Command(zsh, argv[1:]...)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, 23, exit.ExitCode(), string(out))
			if i := slices.Index(args, configPath); i >= 0 {
				args[i] = filepath.Join(home, ".config/sushisoup/repositories.yml")
			}
			require.Equal(t, args, strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"))
		})
	}
}
