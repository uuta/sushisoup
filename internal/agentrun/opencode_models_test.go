package agentrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

const opencodeFixture = `{"location":{"directory":"fixture"},"data":[{"id":"fixture","providerID":"anthropic","type":"chat","variants":[{"id":"max","settings":{}},{"id":"thinking","settings":{}}]},{"id":"AsTrA-model","providerID":"fixture","variants":[{"id":"high"}]},{"id":"no-variants","providerID":"fixture","variants":[]}]}`

const agyModelsFixture = "gemini-4-carbon-medium  Gemini 4 Carbon (Medium)\n" +
	"gemini-4-carbon-high\tGemini 4 Carbon (High)\r\n" +
	"  \t\n" +
	"gemini-pro-orchestrator  Orchestrator (Carbon)\n" +
	"gemini-4-carbon-low  Gemini 4 Carbon (Low)\n" +
	"gemini-4-carbon-xhigh  Gemini 4 Carbon (XHigh)\n" +
	"gemini-4-carbon-max  Gemini 4 Carbon (Max)\n" +
	"gemini-4-carbon-high  Gemini 4 Carbon (High)\n" +
	"AsTrA-preview-high  Astra Preview (High)\n"

func TestAgyModelSettingsCLI(t *testing.T) {
	home := t.TempDir()
	script := "#!/bin/sh\n[ \"$#\" -eq 1 ] && [ \"$1\" = models ] || exit 9\n" +
		"printf 'loading...\\r' >&2\nprintf '%s' '" + agyModelsFixture + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, "agy"), []byte(script), 0700))
	for _, tc := range []struct{ model, effort, message string }{
		{"gemini-4-carbon", "high", ""},
		{"gemini-pro-orchestrator", "default", ""},
		{"gemini-4-carbon-low", "high", "has an effort suffix"},
		{"gemini-pro-orchestrator", "high", "available efforts: [default]"},
		{"AsTrA-preview", "high", "must not contain astra"},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			db, d := ownerDB(t, true)
			d.Home = func() (string, error) { return home, nil }
			d.Environment = []string{"HOME=" + home, "PATH=" + home}
			db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, modelSnapshot("", nil)), nil).Once()
			if tc.message == "" {
				db.EXPECT().SetVerifiedModel(mock.Anything, "engineer", "agy", tc.model, tc.effort).Return(nil).Once()
			}
			code, out, stderr := runOwner(t, "model-settings", []string{"set", "engineer", "agy", tc.model, tc.effort}, d)
			require.Empty(t, out)
			if tc.message == "" {
				require.Zero(t, code, stderr)
				require.Empty(t, stderr)
			} else {
				require.Equal(t, 1, code)
				require.Contains(t, stderr, tc.message)
			}
		})
	}
}

func TestAgyModelSettingsRejectsSuffixedCatalogSelection(t *testing.T) {
	db, d := ownerDB(t, true)
	model := "gemini-4-carbon-low"
	catalog := []*pyjson.Object{pyjson.O("engine", "agy", "model", model, "effort", "high")}
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, pyjson.O("catalog", catalog)), nil).Once()
	d.ModelList = func(context.Context, string) ([]byte, error) {
		t.Fatal("a suffixed agy selection must be rejected before model discovery")
		return nil, nil
	}
	code, out, stderr := runOwner(t, "model-settings", []string{"set", "engineer", "agy", model, "high"}, d)
	require.Empty(t, out)
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "use the base model name with a separate effort")
}

func TestOpencodeModelSettingsCLI(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort, raw, message string
		fetchErr                          error
	}{
		{name: "success", model: "anthropic/fixture", effort: "max", raw: opencodeFixture},
		{name: "retry-success", model: "anthropic/fixture", effort: "max", raw: opencodeFixture},
		{name: "unknown-model", model: "anthropic/missing", effort: "max", raw: opencodeFixture, message: `model "anthropic/missing" was not found`},
		{name: "unknown-effort", model: "anthropic/fixture", effort: "high", raw: opencodeFixture, message: `does not support effort "high"; available efforts: [max, thinking]`},
		{name: "no-variants", model: "fixture/no-variants", effort: "none", raw: opencodeFixture, message: `model "fixture/no-variants" was not found`},
		{name: "astra", model: "fixture/AsTrA-model", effort: "high", raw: opencodeFixture, message: "must not contain astra"},
		{name: "command-failure", fetchErr: errors.New("exit status 1"), message: "could not retrieve opencode model list: exit status 1"},
		{name: "broken-json", raw: `{`, message: "could not retrieve opencode model list: invalid JSON"},
		{name: "empty-data", raw: `{"data":[]}`, message: "could not retrieve opencode model list: data is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, d := ownerDB(t, true)
			db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, pyjson.O("catalog", []*pyjson.Object{})), nil).Once()
			calls := 0
			d.ModelListWait = func(time.Duration) {}
			d.ModelList = func(context.Context, string) ([]byte, error) {
				calls++
				if tc.name == "retry-success" && calls == 1 {
					return []byte(`{"data":[]}`), nil
				}
				return []byte(tc.raw), tc.fetchErr
			}
			if tc.message == "" {
				db.EXPECT().SetVerifiedModel(mock.Anything, "engineer", "opencode", tc.model, tc.effort).Return(nil).Once()
			}
			code, out, errout := runOwner(t, "model-settings", []string{"set", "engineer", "opencode", tc.model, tc.effort}, d)
			wantCalls := 1
			if tc.name == "retry-success" {
				wantCalls = 2
			}
			if tc.name == "empty-data" {
				wantCalls = 3
			}
			require.Equal(t, wantCalls, calls)
			require.Empty(t, out)
			if tc.message == "" {
				require.Zero(t, code)
				require.Empty(t, errout)
			} else {
				require.Equal(t, 1, code)
				require.Contains(t, errout, tc.message)
				// No mutation method is expected on the mock in any failure case.
			}
		})
	}
}

func TestFetchOpencodeModels(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n[ \"$*\" = 'api GET /api/model' ] || exit 9\nprintf '%s' '"+opencodeFixture+"'\n"), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	raw, err := fetchModelList(t.Context(), "opencode", dir, os.Environ())
	require.NoError(t, err)
	require.JSONEq(t, opencodeFixture, string(raw))
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 3\n"), 0700))
	_, err = fetchModelList(t.Context(), "opencode", dir, os.Environ())
	require.Error(t, err)
}

func TestModelSettingsDiscoversModelsInResolvedHome(t *testing.T) {
	home, ambient := t.TempDir(), t.TempDir()
	t.Setenv("HOME", ambient)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".config/sushisoup"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".config/sushisoup/env"), []byte("PATH=\"$HOME\"\nSUSHISOUP_DATABASE_URL=secret-sentinel\nSUSHISOUP_SLACK_WEBHOOK_URL=secret-sentinel\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "opencode"), []byte(`#!/bin/sh
[ "$PWD" -ef "$HOME" ] && [ "$*" = 'api GET /api/model' ] &&
[ -z "${SUSHISOUP_DATABASE_URL+x}${SUSHISOUP_SLACK_WEBHOOK_URL+x}" ] || exit 91
printf '%s' '`+opencodeFixture+"'"+"\n"), 0700))
	env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home}, runtimeenv.AccountHome)
	require.NoError(t, err)
	db, d := ownerDB(t, true)
	d.Home, d.Environment = env.Home, env.Child()
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, pyjson.O("catalog", []*pyjson.Object{})), nil).Once()
	db.EXPECT().SetVerifiedModel(mock.Anything, "engineer", "opencode", "anthropic/fixture", "max").Return(nil).Once()
	code, out, stderr := runOwner(t, "model-settings", []string{"set", "engineer", "opencode", "anthropic/fixture", "max"}, d)
	require.Zero(t, code, stderr)
	require.Empty(t, out)
}
