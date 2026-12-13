package agentrun

import (
	"context"
	"errors"
	"github.com/uuta/sushisoup/internal/store"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

const codexModelsFixture = `{"models":[{"slug":"gpt-6.2-sol","visibility":"list","supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"}]},{"slug":"hidden","visibility":"hide","supported_reasoning_levels":[{"effort":"high"}]},{"slug":"AsTrA","visibility":"list","supported_reasoning_levels":[{"effort":"max"}]},{"slug":"","visibility":"list","supported_reasoning_levels":[{"effort":"low"}]},{"slug":"no-effort","visibility":"list","supported_reasoning_levels":[]}]}`
const claudeModelsFixture = `{"type":"system","subtype":"init","response":"unrelated payload"}
{"type":"control_response","response":{"subtype":"success","request_id":"r1","response":{"models":[{"value":"default","supportedEffortLevels":["high"]},{"value":"opus","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"]},{"value":"haiku","supportsEffort":false}]}}}
{"type":"result","subtype":"success"}
`

func TestModelChoices(t *testing.T) {
	for _, tc := range []struct {
		engine, raw string
		want        []ModelChoice
	}{
		{"codex", codexModelsFixture, []ModelChoice{{"gpt-6.2-sol", []string{"low", "medium", "high"}}, {"catalog-only", []string{"custom"}}}},
		{"claude", claudeModelsFixture, []ModelChoice{{"opus", []string{"low", "medium", "high", "xhigh", "max"}}, {"claude-opus-5-5", []string{"high"}}}},
		{"opencode", opencodeFixture, []ModelChoice{{"anthropic/fixture", []string{"max", "thinking"}}}},
		{"agy", agyModelsFixture, []ModelChoice{{"gemini-4-carbon", []string{"medium", "high", "low", "xhigh", "max"}}, {"gemini-pro-orchestrator", []string{"default"}}, {"older-fixed-model", []string{"default"}}}},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			catalog := []*pyjson.Object{
				pyjson.O("engine", "codex", "model", "gpt-6.2-sol", "effort", "high"),
				pyjson.O("engine", "codex", "model", "catalog-only", "effort", "custom"),
				pyjson.O("engine", "claude", "model", "claude-opus-5-5", "effort", "high"),
				pyjson.O("engine", "agy", "model", "older-fixed-model", "effort", "default"),
				pyjson.O("engine", "agy", "model", "gemini-4-carbon", "effort", "low"),
				pyjson.O("engine", tc.engine, "model", "AsTrA", "effort", "high"),
				pyjson.O("engine", tc.engine, "model", " ", "effort", "high"),
				pyjson.O("engine", tc.engine, "model", "empty-effort", "effort", ""),
			}
			got, err := ModelChoices(t.Context(), tc.engine, fixtureRows[store.CatalogModel](t, catalog), func(_ context.Context, engine string) ([]byte, error) {
				require.Equal(t, tc.engine, engine)
				return []byte(tc.raw), nil
			}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestAgyInvalidModelList(t *testing.T) {
	for _, tc := range []struct{ output, message string }{
		{"  \t\r\n", "data is empty"},
		{"slug\t  ", "invalid output: line 1 is missing a model display name"},
		{"valid  Model\ninvalid  Na\x1bme", "invalid output: line 2 contains invalid UTF-8 or control characters"},
		{"invalid\vname  Model", "invalid output: line 1 contains invalid UTF-8 or control characters"},
		{"-low  Missing base", "invalid output: line 1 is missing a base model name"},
	} {
		t.Run(tc.message, func(t *testing.T) {
			got, err := ModelChoices(t.Context(), "agy", nil, func(context.Context, string) ([]byte, error) {
				return []byte(tc.output), nil
			}, nil)
			require.ErrorContains(t, err, "could not retrieve agy model list: "+tc.message)
			require.Nil(t, got)
		})
	}
}

func TestOpencodeEmptyRetry(t *testing.T) {
	for _, succeeds := range []bool{true, false} {
		calls, waits := 0, 0
		got, err := ModelChoices(t.Context(), "opencode", nil, func(context.Context, string) ([]byte, error) {
			calls++
			if succeeds && calls == 2 {
				return []byte(opencodeFixture), nil
			}
			return []byte(`{"data":[]}`), nil
		}, func(d time.Duration) { require.Equal(t, time.Second, d); waits++ })
		if succeeds {
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Equal(t, 2, calls)
			require.Equal(t, 1, waits)
		} else {
			require.ErrorContains(t, err, "data is empty")
			require.Equal(t, 3, calls)
			require.Equal(t, 2, waits)
		}
	}
}

func TestModelSetCLI(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		raw, model, effort, available := codexModelsFixture, "gpt-6.2-sol", "medium", "[low, medium]"
		if engine == "claude" {
			raw, model, effort, available = claudeModelsFixture, "opus", "max", "[low, medium, high, xhigh, max]"
		}
		for _, scenario := range []string{"success", "unknown-model", "unknown-effort", "command-failure", "broken-json", "empty-list"} {
			t.Run(engine+"/"+scenario, func(t *testing.T) {
				db, d := ownerDB(t, true)
				db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, pyjson.O("catalog", []*pyjson.Object{})), nil).Once()
				selectedModel, selectedEffort, output := model, effort, raw
				message := ""
				var fetchErr error
				switch scenario {
				case "unknown-model":
					selectedModel = "missing"
					message = `model "missing" was not found`
				case "unknown-effort":
					selectedEffort = "unsupported"
					message = `does not support effort "unsupported"; available efforts: ` + available
				case "command-failure":
					fetchErr = errors.New("exit status 3")
					message = "could not retrieve " + engine + " model list: exit status 3"
				case "broken-json":
					output = "{"
					message = "invalid JSON"
				case "empty-list":
					output = `{"models":[]}`
					message = "data is empty"
				}
				d.ModelList = func(_ context.Context, got string) ([]byte, error) {
					require.Equal(t, engine, got)
					return []byte(output), fetchErr
				}
				if scenario == "success" {
					db.EXPECT().SetVerifiedModel(mock.Anything, "engineer", engine, model, effort).Return(nil).Once()
				}
				code, out, errout := runOwner(t, "model-settings", []string{"set", "engineer", engine, selectedModel, selectedEffort}, d)
				require.Empty(t, out)
				if message == "" {
					require.Zero(t, code)
					require.Empty(t, errout)
				} else {
					require.Equal(t, 1, code)
					require.Contains(t, errout, message)
				}
			})
		}
	}
}

func TestCatalogSetSkipsCLI(t *testing.T) {
	for _, engine := range []string{"codex", "claude", "opencode", "agy"} {
		t.Run(engine, func(t *testing.T) {
			db, d := ownerDB(t, true)
			model := "catalog-only"
			if engine == "claude" {
				model = "claude-opus-5-5"
			}
			db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, pyjson.O("catalog", []*pyjson.Object{pyjson.O("engine", engine, "model", model, "effort", "high")})), nil).Once()
			db.EXPECT().ModelSettings(mock.Anything, "set", []string{"engineer", engine, model, "high"}).Return(nil, nil).Once()
			d.ModelList = func(context.Context, string) ([]byte, error) {
				t.Fatal("catalog hit must not invoke CLI")
				return nil, nil
			}
			code, _, errout := runOwner(t, "model-settings", []string{"set", "engineer", engine, model, "high"}, d)
			require.Zero(t, code)
			require.Empty(t, errout)
		})
	}
}

func TestFetchCodexAndClaudeModels(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			dir := t.TempDir()
			output := codexModelsFixture
			wantArgs := []string{"debug", "models"}
			if engine == "claude" {
				output = claudeModelsFixture
				wantArgs = []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--settings", `{"disableAllHooks":true}`, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--disable-slash-commands"}
			}
			quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
			script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + quote(filepath.Join(dir, "args")) + "\n"
			if engine == "claude" {
				script += "cat > " + quote(filepath.Join(dir, "stdin")) + "\n"
			}
			script += "printf '%s' " + quote(output) + "\n"
			path := filepath.Join(dir, engine)
			require.NoError(t, os.WriteFile(path, []byte(script), 0700))
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			raw, err := fetchModelList(t.Context(), engine, dir, os.Environ())
			require.NoError(t, err)
			require.Equal(t, output, string(raw))
			args, err := os.ReadFile(filepath.Join(dir, "args"))
			require.NoError(t, err)
			require.Equal(t, strings.Join(wantArgs, "\n")+"\n", string(args))
			if engine == "claude" {
				stdin, err := os.ReadFile(filepath.Join(dir, "stdin"))
				require.NoError(t, err)
				require.Equal(t, `{"type":"control_request","request_id":"r1","request":{"subtype":"initialize"}}`+"\n", string(stdin))
			}
			require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 3\n"), 0700))
			_, err = fetchModelList(t.Context(), engine, dir, os.Environ())
			require.Error(t, err)
		})
	}
}
