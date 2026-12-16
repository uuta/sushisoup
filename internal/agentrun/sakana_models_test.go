package agentrun

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

const sakanaModelsFixture = `{"providers":[{"id":"sakana","models":[
	{"id":"fugu-max","context_window":1000000,"disabled":false},
	{"id":"fugu-disabled","context_window":1000000,"disabled":true}
]}]}`

func TestSakanaModelSettingsDiscoversRelativeOwnerHome(t *testing.T) {
	ownerDir, worktree := t.TempDir(), t.TempDir()
	const relativeHome = "provider-home"
	for dir, models := range map[string]string{
		ownerDir: sakanaModelsFixture,
		worktree: `{"providers":[{"models":[{"id":"branch-model"}]}]}`,
	} {
		cache := filepath.Join(dir, relativeHome, ".sakana")
		require.NoError(t, os.MkdirAll(cache, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(cache, "models.json"), []byte(models), 0600))
	}
	env, err := runtimeenv.Resolve(func() (string, error) { return worktree, nil },
		[]string{"HOME=" + relativeHome, runtimeenv.FileKey + "="}, func() (string, error) { return ownerDir, nil })
	require.NoError(t, err)
	db, d := ownerDB(t, true)
	d.Home, d.sakanaHome, d.Environment = env.Home, env.SakanaHome, env.Child()
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, modelSnapshot("", nil)), nil).Once()
	db.EXPECT().SetVerifiedModel(mock.Anything, "pm", "sakana", "fugu-max", "high").Return(nil).Once()
	var out, stderr bytes.Buffer
	code := Run("model-settings", []string{"set", "pm", "sakana", "fugu-max", "high"}, worktree, d, &out, &stderr)
	require.Zero(t, code, stderr.String())
}

func TestSakanaModelCacheFollowsSymlinksBeforeParent(t *testing.T) {
	ownerDir := t.TempDir()
	target := filepath.Join(ownerDir, "target", "child")
	require.NoError(t, os.MkdirAll(target, 0700))
	require.NoError(t, os.Symlink(target, filepath.Join(ownerDir, "link")))
	for home, models := range map[string]string{
		filepath.Join(ownerDir, "target", "provider-home"): sakanaModelsFixture,
		filepath.Join(ownerDir, "provider-home"):           `{"providers":[{"models":[{"id":"wrong-model"}]}]}`,
	} {
		cache := filepath.Join(home, ".sakana")
		require.NoError(t, os.MkdirAll(cache, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(cache, "models.json"), []byte(models), 0600))
	}
	const relative = "link/../provider-home"
	for name, configured := range map[string]string{"relative": relative, "absolute": ownerDir + "/" + relative} {
		t.Run(name, func(t *testing.T) {
			env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + configured, runtimeenv.FileKey + "="},
				func() (string, error) { return ownerDir, nil })
			require.NoError(t, err)
			home, err := env.SakanaHome()
			require.NoError(t, err)
			raw, err := fetchModelList(t.Context(), "sakana", home, env.Child())
			require.NoError(t, err)
			require.JSONEq(t, sakanaModelsFixture, string(raw))
		})
	}
}

func TestSakanaModelCache(t *testing.T) {
	home, custom := t.TempDir(), t.TempDir()
	t.Setenv("SAKANA_HOME", custom)
	for _, dir := range []string{home, custom} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, ".sakana"), 0700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(custom, "models.json"), []byte(sakanaModelsFixture), 0600))
	cache := filepath.Join(home, ".sakana", "models.json")
	fetch := func(ctx context.Context, engine string) ([]byte, error) {
		return fetchModelList(ctx, engine, home, os.Environ())
	}
	for _, tc := range []struct {
		name, data string
	}{
		{"missing", ""},
		{"empty file", " "},
		{"empty list", `{"providers":[]}`},
		{"disabled only", `{"providers":[{"models":[{"id":"fugu-disabled","disabled":true}]}]}`},
		{"enabled", sakanaModelsFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name != "missing" {
				require.NoError(t, os.WriteFile(cache, []byte(tc.data), 0600))
			}
			choices, err := ModelChoices(t.Context(), "sakana", nil, fetch, nil)
			if tc.name != "enabled" {
				require.ErrorContains(t, err, sakanaCacheHelp)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []ModelChoice{{"fugu-max", []string{"high", "xhigh"}}}, choices)
		})
	}
}

func TestSakanaModelSettingsSet(t *testing.T) {
	for _, tc := range []struct {
		role, model, effort, want string
	}{
		{"engineer", "fugu-max", "high", "sakana is unavailable for the engineer role"},
		{"pm", "fugu-max", "low", "does not support effort \"low\""},
		{"pm", "fugu-disabled", "high", "was not found in sakana model list"},
		{"pm", "fugu-max", "high", ""},
		{"review.lightweight.manager", "fugu-max", "xhigh", ""},
	} {
		t.Run(tc.role+"/"+tc.model+"/"+tc.effort, func(t *testing.T) {
			db, d := ownerDB(t, true)
			d.ModelList = func(ctx context.Context, engine string) ([]byte, error) {
				require.NotEqual(t, "engineer", tc.role)
				return fixtureModelList(ctx, engine)
			}
			if tc.role != "engineer" {
				snapshot := modelSnapshot("", nil)
				snapshot.Set("catalog", []*pyjson.Object{
					pyjson.O("engine", "sakana", "model", "fugu-disabled", "effort", "high"),
				})
				db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, snapshot), nil).Once()
			}
			if tc.want == "" {
				db.EXPECT().SetVerifiedModel(mock.Anything, tc.role, "sakana", tc.model, tc.effort).Return(nil).Once()
			}
			code, out, stderr := runOwner(t, "model-settings", []string{"set", tc.role, "sakana", tc.model, tc.effort}, d)
			require.Empty(t, out)
			if tc.want == "" {
				require.Zero(t, code, stderr)
				require.Empty(t, stderr)
			} else {
				require.Equal(t, 1, code)
				require.Contains(t, stderr, tc.want)
			}
		})
	}
}

func TestSakanaModelSettingsPicker(t *testing.T) {
	db, d := ownerDB(t, true)
	snapshot := fixtureModelSettings(t, modelSnapshot("", nil))
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(snapshot, nil).Times(4)
	db.EXPECT().SetVerifiedModel(mock.Anything, "pm", "sakana", "fugu-max", "xhigh").Return(nil).Once()
	d.ModelList = fixtureModelList
	d.Terminals = func() (bool, bool) { return true, true }
	step := 0
	d.SelectModelSetting = func(prompt ModelSettingsPrompt) (int, error) {
		step++
		switch step {
		case 1:
			return 0, nil // Engineer
		case 2:
			<-prompt.models.ready
			require.NotContains(t, prompt.loaded().Options, "sakana / fugu-max")
			return 0, errModelSettingsBack
		case 3:
			return 1, nil // PM
		case 4:
			<-prompt.models.ready
			options := prompt.loaded().Options
			require.NotContains(t, options, "sakana / fugu-disabled")
			index := slices.Index(options, "sakana / fugu-max")
			require.NotEqual(t, -1, index)
			return index, nil
		case 5:
			require.Equal(t, []string{"high", "xhigh"}, prompt.Options)
			return 1, nil
		default:
			return 0, errModelSettingsBack
		}
	}
	code, _, stderr := runOwner(t, "model-settings", nil, d)
	require.Zero(t, code, stderr)
}
