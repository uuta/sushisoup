package up

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/uuta/sushisoup/internal/runtimeenv"
)

// renewClaudeSignIn reports failures through worker.loop, which logs the exit
// code without logging the profile path, credentials, or CLI output.
func renewClaudeSignIn(env runtimeenv.Environment, timeout time.Duration) int {
	key := "CLAUDE_CONFIG_DIR"
	dir, _ := env.ChildLookup(key)
	if dir == "" {
		key = "HOME"
		var err error
		dir, err = env.Home()
		if err != nil {
			return 1
		}
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return 1
	}
	profile := absolute
	if key == "HOME" {
		profile = filepath.Join(absolute, ".claude")
	}
	raw, err := os.ReadFile(filepath.Join(profile, ".credentials.json"))
	if os.IsNotExist(err) {
		return 0
	}
	var credentials struct {
		OAuth struct {
			ExpiresAt *int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err != nil || json.Unmarshal(raw, &credentials) != nil {
		return 1
	}
	if credentials.OAuth.ExpiresAt == nil || time.Until(time.UnixMilli(*credentials.OAuth.ExpiresAt)) > 5*time.Minute {
		return 0
	}
	scratch, err := os.MkdirTemp(env.Get("TMPDIR"), "sushisoup-claude-")
	if err != nil {
		return 1
	}
	defer os.RemoveAll(scratch)
	child := env.Child()
	if absolute != dir {
		// The CLI changes directory, but must still use the profile we checked.
		child = append(child, key+"="+absolute)
	}
	ctx, cancel := context.WithTimeout(env.CommandContext(), timeout)
	defer cancel()
	cmd := runtimeenv.Command(ctx, child, "claude", "-p", "/cost", "--no-session-persistence", "--strict-mcp-config")
	cmd.Dir = scratch
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}
