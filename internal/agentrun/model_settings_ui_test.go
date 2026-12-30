package agentrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func modelSnapshot(overrideRole string, override []any) *pyjson.Object {
	roles := pyjson.O()
	for _, field := range store.RoleDefaults().Fields {
		effective := field.Value
		var value any
		if field.Key == overrideRole && override != nil {
			effective, value = override, override
		}
		roles.Set(field.Key, pyjson.O("default", field.Value, "override", value, "effective", effective))
	}
	return pyjson.O("roles", roles, "catalog", []*pyjson.Object{})
}

func fixtureModelList(_ context.Context, engine string) ([]byte, error) {
	return []byte(map[string]string{"codex": codexModelsFixture, "claude": claudeModelsFixture, "opencode": opencodeFixture, "agy": agyModelsFixture, "sakana": sakanaModelsFixture}[engine]), nil
}

func TestModelRoleRows(t *testing.T) {
	// Even an override equal to the default has an override marker.
	for _, override := range [][]any{nil, {"opencode", "anthropic/fixture", "thinking"}, {"codex", "gpt-6.1-sol", "medium"}} {
		snapshot := modelSnapshot("engineer", override)
		rows := modelRoleRows(fixtureModelSettings(t, snapshot))
		roles := obj(snapshot.Get("roles"))
		require.Len(t, rows, len(roles.Fields))
		for i, field := range roles.Fields {
			row := rows[i]
			require.Equal(t, field.Key, row.Role)
			require.Equal(t, obj(field.Value).Get("effective"), []any{row.Engine, row.Model, row.Effort})
			require.Equal(t, i == 0 && override != nil, row.Override)
		}
		prompt := rolePrompt(rows, "failure reason")
		require.Contains(t, prompt.Title, "ROLE")
		require.Equal(t, "failure reason", prompt.Description)
		require.Equal(t, override != nil, strings.Contains(prompt.Options[0], "*"))
	}
}

func TestModelSettingChoices(t *testing.T) {
	catalog := []*pyjson.Object{pyjson.O("engine", "codex", "model", "catalog-only", "effort", "custom")}
	for _, failed := range append([]string{""}, modelSettingsEngines[:]...) {
		t.Run("failed="+failed, func(t *testing.T) {
			models := startModelSettingsModels(t.Context(), fixtureRows[store.CatalogModel](t, catalog), func(_ context.Context, engine string) ([]byte, error) {
				if engine == failed {
					return nil, errors.New("unavailable")
				}
				return fixtureModelList(t.Context(), engine)
			}, nil)
			<-models.ready
			choices := models.choices
			prompt := (ModelSettingsPrompt{Filter: true, models: models}).loaded()
			require.Equal(t, "Reset to default", prompt.Options[0])
			require.Empty(t, choices[0].Engine)
			require.True(t, prompt.Filter)
			for _, engine := range modelSettingsEngines {
				found := false
				for i, choice := range choices[1:] {
					require.Equal(t, choice.Engine+" / "+choice.Model, prompt.Options[i+1])
					if choice.Engine == engine {
						found = true
					}
				}
				require.Equal(t, engine != failed, found)
			}
			if failed == "" {
				require.Empty(t, prompt.Description)
				require.Contains(t, prompt.Options, "codex / catalog-only")
			} else if failed == "sakana" {
				require.Equal(t, "could not retrieve sakana model list: unavailable", prompt.Description)
			} else {
				require.Equal(t, "Could not load "+failed+" models", prompt.Description)
			}
		})
	}
}

func TestInteractiveModelSettingsCommand(t *testing.T) {
	for _, terminals := range [][2]bool{{true, true}, {false, true}, {true, false}, {false, false}} {
		t.Run(fmt.Sprint(terminals), func(t *testing.T) {
			interactive := terminals[0] && terminals[1]
			d := Dependencies{Terminals: func() (bool, bool) { return terminals[0], terminals[1] }, Open: func(bool) (Store, error) { t.Fatal("nonterminal opened DB"); return nil, nil }}
			if interactive {
				db, deps := ownerDB(t, true)
				d.Open = deps.Open
				d.ModelList = fixtureModelList
				returned := false
				db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).RunAndReturn(func(context.Context, string, []string, ...func(*store.ModelSettingsSnapshot) error) (*store.ModelSettingsSnapshot, error) {
					returned = true
					return fixtureModelSettings(t, modelSnapshot("", nil)), nil
				}).Once()
				d.SelectModelSetting = func(prompt ModelSettingsPrompt) (int, error) {
					require.True(t, returned)
					require.Len(t, prompt.Options, 16)
					return 0, errModelSettingsBack
				}
			}
			code, _, errout := runOwner(t, "model-settings", nil, d)
			if interactive {
				require.Zero(t, code)
				require.Empty(t, errout)
			} else {
				require.Equal(t, 2, code)
				require.Contains(t, errout, "a model-settings subcommand is required")
			}
		})
	}
}

func TestEditModelSettingsSaveResetAndFailure(t *testing.T) {
	for _, scenario := range []string{"save", "reset", "failure", "validation-failure"} {
		t.Run(scenario, func(t *testing.T) {
			db, d := ownerDB(t, true)
			before := modelSnapshot("", nil)
			after := modelSnapshot("pm.challenger", []any{"codex", "gpt-6.2-sol", "medium"})
			if scenario == "reset" {
				before, after = after, before
			}
			if scenario == "failure" || scenario == "validation-failure" {
				after = before
			}
			db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, before), nil).Once()
			if scenario == "reset" {
				db.EXPECT().ModelSettings(mock.Anything, "reset", []string{"pm.challenger"}).Return(nil, nil).Once()
			} else {
				db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, before), nil).Once()
				if scenario != "validation-failure" {
					var saveErr error
					if scenario == "failure" {
						saveErr = errors.New("write rejected")
					}
					db.EXPECT().SetVerifiedModel(mock.Anything, "pm.challenger", "codex", "gpt-6.2-sol", "medium").Return(saveErr).Once()
				}
			}
			db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, after), nil).Once()
			var fetchCalls atomic.Int32
			d.ModelList = func(_ context.Context, engine string) ([]byte, error) {
				calls := fetchCalls.Add(1)
				if scenario == "validation-failure" && calls > int32(len(modelSettingsEngines)) {
					return nil, errors.New("model list unavailable")
				}
				return fixtureModelList(t.Context(), engine)
			}
			step := 0
			d.Terminals = func() (bool, bool) { return true, true }
			d.SelectModelSetting = func(prompt ModelSettingsPrompt) (int, error) {
				if prompt.models != nil {
					<-prompt.models.ready
					prompt = prompt.loaded()
				}
				step++
				switch step {
				case 1:
					require.Contains(t, prompt.Options[2], "pm.challenger")
					return 2, nil
				case 2:
					if scenario == "reset" {
						return 0, nil
					}
					require.Equal(t, "codex / gpt-6.2-sol", prompt.Options[1])
					return 1, nil
				case 3:
					if scenario != "reset" {
						require.Equal(t, []string{"low", "medium"}, prompt.Options)
						return 1, nil
					}
				}
				expected := rolePrompt(modelRoleRows(fixtureModelSettings(t, after)), prompt.Description)
				expected.Selected = 2
				require.Equal(t, expected, prompt)
				picker := newModelSettingsPicker(prompt, t.Context())
				assertPickerCursor(t, picker, "pm.challenger")
				if scenario == "failure" {
					require.Equal(t, "Could not save: write rejected", prompt.Description)
				}
				if scenario == "validation-failure" {
					require.Contains(t, prompt.Description, "Could not save: could not retrieve codex model list: model list unavailable")
				}
				return 0, errModelSettingsBack
			}
			code, _, errout := runOwner(t, "model-settings", nil, d)
			require.Zero(t, code)
			require.Empty(t, errout)
		})
	}
}

func TestModelSettingsBackNavigation(t *testing.T) {
	db, d := ownerDB(t, true)
	snapshot := modelSnapshot("", nil)
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, snapshot), nil).Twice()
	d.ModelList = fixtureModelList
	d.Terminals = func() (bool, bool) { return true, true }
	step := 0
	d.SelectModelSetting = func(prompt ModelSettingsPrompt) (int, error) {
		step++
		switch step {
		case 1:
			require.True(t, prompt.Quit)
			return 4, nil
		case 2:
			require.True(t, prompt.Filter)
			return 1, nil
		case 3:
			require.Equal(t, []string{"low", "medium"}, prompt.Options)
			return 0, errModelSettingsBack
		case 4:
			require.True(t, prompt.Filter)
			return 0, errModelSettingsBack
		case 5:
			require.True(t, prompt.Quit)
			require.Equal(t, 4, prompt.Selected)
			assertPickerCursor(t, newModelSettingsPicker(prompt, t.Context()), modelRoleRows(fixtureModelSettings(t, snapshot))[4].Role)
			return 0, errModelSettingsBack
		default:
			t.Fatal("unexpected screen")
			return 0, nil
		}
	}
	code, _, errout := runOwner(t, "model-settings", nil, d)
	require.Zero(t, code)
	require.Empty(t, errout)
	require.Equal(t, 5, step)
}

func TestModelSettingsScreenFailure(t *testing.T) {
	db := newSelectedStore(t)
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, modelSnapshot("", nil)), nil).Once()
	require.ErrorContains(t, editModelSettings(t.Context(), db, fixtureModelList, nil, func(ModelSettingsPrompt) (int, error) { return 0, io.ErrUnexpectedEOF }), "unexpected EOF")
}

func assertPickerCursor(t *testing.T, picker *modelSettingsPicker, option string) {
	t.Helper()
	require.Regexp(t, "(?m)^> "+regexp.QuoteMeta(option)+`(?: |$)`, picker.View())
}

func TestModelSettingsPickerRoleViewport(t *testing.T) {
	rows := modelRoleRows(fixtureModelSettings(t, modelSnapshot("", nil)))
	require.Len(t, rows, 16)
	prompt := rolePrompt(rows, "")
	for _, height := range []int{40, 10} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			picker := newModelSettingsPicker(prompt, t.Context())
			picker.Update(tea.WindowSizeMsg{Width: 120, Height: height})
			for i, row := range rows {
				if i > 0 {
					picker.Update(tea.KeyMsg{Type: tea.KeyDown})
				}
				assertPickerCursor(t, picker, row.Role)
				view := picker.View()
				require.LessOrEqual(t, strings.Count(view, "\n")+1, height)
				if height == 40 {
					for _, expected := range rows {
						require.Contains(t, view, expected.Role+" ")
					}
				}
			}
			if height == 10 {
				require.NotContains(t, picker.View(), "engineer")
				picker.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
				require.Contains(t, picker.View(), "engineer")
			}
		})
	}
}

func TestModelSettingsPickerSmallListsFit(t *testing.T) {
	for _, filter := range []bool{false, true} {
		prompt := ModelSettingsPrompt{Title: "title", Filter: filter, Options: []string{"first", "second", "third"}}
		picker := newModelSettingsPicker(prompt, t.Context())
		picker.Update(tea.WindowSizeMsg{Width: 120, Height: 10})
		picker.Update(tea.KeyMsg{Type: tea.KeyDown})
		picker.Update(tea.KeyMsg{Type: tea.KeyDown})
		assertPickerCursor(t, picker, "third")
		for _, option := range prompt.Options {
			require.Contains(t, picker.View(), option)
		}
	}
}

func TestModelSettingsPickerLoadsOnceWithoutBlocking(t *testing.T) {
	db := newSelectedStore(t)
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, modelSnapshot("", nil)), nil).Times(3)
	started := make(chan string, len(modelSettingsEngines))
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	fetch := func(ctx context.Context, engine string) ([]byte, error) {
		if calls.Add(1) <= int32(len(modelSettingsEngines)) {
			started <- engine
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if engine == "claude" {
			return nil, errors.New("unavailable")
		}
		return fixtureModelList(t.Context(), engine)
	}

	step := 0
	choose := func(prompt ModelSettingsPrompt) (int, error) {
		step++
		picker := newModelSettingsPicker(prompt, t.Context())
		picker.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
		switch step {
		case 1, 5:
			require.Contains(t, picker.View(), "engineer")
			if step == 1 {
				seen := make([]string, 0, len(modelSettingsEngines))
				timeout := time.NewTimer(5 * time.Second)
				defer timeout.Stop()
				for range modelSettingsEngines {
					select {
					case engine := <-started:
						seen = append(seen, engine)
					case <-timeout.C:
						t.Fatal("all engine fetches must start before selecting a role")
					}
				}
				require.ElementsMatch(t, modelSettingsEngines, seen)
			}
			picker.Update(tea.KeyMsg{Type: tea.KeyDown})
			picker.Update(tea.KeyMsg{Type: tea.KeyEnter})
		case 2:
			require.Contains(t, picker.View(), "Loading models…")
			picker.Update(tea.KeyMsg{Type: tea.KeyEnter})
			require.False(t, picker.done)
			require.NotContains(t, picker.View(), "Reset to default")
			cmd := picker.Init()
			unblock()
			picker.Update(cmd())
			require.NotContains(t, picker.View(), "Loading models…")
			require.Contains(t, picker.View(), "Reset to default")
			require.Contains(t, picker.View(), "Could not load claude models")
			require.Contains(t, picker.View(), "opencode / ")
			picker.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("gpt-6.2-sol")})
			assertPickerCursor(t, picker, "codex / gpt-6.2-sol")
			picker.Update(tea.KeyMsg{Type: tea.KeyEnter})
			require.Positive(t, picker.selected)
		case 3:
			require.Contains(t, picker.View(), "pm / codex / gpt-6.2-sol / effort")
			picker.Update(tea.KeyMsg{Type: tea.KeyEsc})
		case 4, 6:
			require.Contains(t, picker.View(), "Reset to default")
			require.Contains(t, picker.View(), "Could not load claude models")
			picker.Update(tea.KeyMsg{Type: tea.KeyEsc})
		case 7:
			require.Contains(t, picker.View(), "ROLE")
			picker.Update(tea.KeyMsg{Type: tea.KeyEsc})
		default:
			t.Fatalf("unexpected screen %d", step)
		}
		require.True(t, picker.done)
		return picker.selected, picker.err
	}

	require.NoError(t, editModelSettings(t.Context(), db, fetch, nil, choose))
	require.Equal(t, int32(len(modelSettingsEngines)), calls.Load())
	require.Equal(t, 7, step)
}

func TestModelSettingsPickerKeys(t *testing.T) {
	prompt := ModelSettingsPrompt{Title: "model", Options: []string{"Reset to default", "opencode / query"}, Filter: true}
	picker := newModelSettingsPicker(prompt, t.Context())
	picker.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	require.False(t, picker.done)
	for _, input := range []string{"\x1b[B\r", "/ q\r"} {
		selected, err := selectModelSetting(t.Context(), prompt, strings.NewReader(input), io.Discard)
		require.NoError(t, err)
		require.Equal(t, 1, selected)
	}
	selected, err := selectModelSetting(t.Context(), prompt, strings.NewReader("no-match\x1b[A\r\x1b"), io.Discard)
	require.ErrorIs(t, err, errModelSettingsBack)
	require.Equal(t, -1, selected)

	for _, test := range []struct {
		prompt ModelSettingsPrompt
		key    tea.KeyMsg
	}{
		{ModelSettingsPrompt{Quit: true}, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")}},
		{prompt, tea.KeyMsg{Type: tea.KeyEsc}},
		{ModelSettingsPrompt{}, tea.KeyMsg{Type: tea.KeyEsc}},
	} {
		picker := newModelSettingsPicker(test.prompt, t.Context())
		picker.Update(test.key)
		require.ErrorIs(t, picker.err, errModelSettingsBack)
	}
}

func TestModelSettingsViewsUseEnglish(t *testing.T) {
	models := &modelSettingsModels{ready: make(chan struct{})}
	loading := newModelSettingsPicker(ModelSettingsPrompt{Title: "engineer / model", Filter: true, models: models}, t.Context())
	model := newModelSettingsPicker(ModelSettingsPrompt{
		Title: "engineer / model", Filter: true,
		Options: []string{"Reset to default", "codex / fixture"}, Description: "Could not load claude models",
	}, t.Context())
	role := newModelSettingsPicker(rolePrompt(modelRoleRows(fixtureModelSettings(t, modelSnapshot("", nil))), "Could not save: write rejected"), t.Context())
	effort := newModelSettingsPicker(ModelSettingsPrompt{Title: "engineer / codex / fixture / effort", Options: []string{"medium"}}, t.Context())
	for _, picker := range []*modelSettingsPicker{loading, role, model, effort} {
		require.NotRegexp(t, `[\p{Hiragana}\p{Katakana}\p{Han}]`, picker.View())
		require.Contains(t, picker.View(), "back / quit")
	}
	model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("no-match")})
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Contains(t, model.View(), "Choose an option")
	require.NotRegexp(t, `[\p{Hiragana}\p{Katakana}\p{Han}]`, model.View())
}

var modelSettingsCLIEngines = [...]string{"codex", "claude", "opencode", "agy"}

func TestInteractiveModelSettingsCLIUsesHome(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	bin, logs := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SUSHISOUP_TEST_MODEL_CWD_LOGS", logs)
	for _, engine := range modelSettingsCLIEngines {
		output, err := fixtureModelList(t.Context(), engine)
		require.NoError(t, err)
		script := `#!/bin/sh
pwd -P >> "$SUSHISOUP_TEST_MODEL_CWD_LOGS/` + engine + `"
cat <<'MODEL_LIST'
` + string(output) + `
MODEL_LIST
`
		require.NoError(t, os.WriteFile(filepath.Join(bin, engine), []byte(script), 0o700))
	}
	db, d := ownerDB(t, true)
	snapshot := modelSnapshot("", nil)
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, snapshot), nil).Times(3)
	db.EXPECT().SetVerifiedModel(mock.Anything, "engineer", "agy", "gemini-4-carbon", "high").Return(nil).Once()
	d.Environment = os.Environ()
	d.Home = func() (string, error) { return home, nil }
	d.Terminals = func() (bool, bool) { return true, true }
	step := 0
	d.SelectModelSetting = func(prompt ModelSettingsPrompt) (int, error) {
		step++
		switch step {
		case 1:
			return 0, nil
		case 2:
			<-prompt.models.ready
			picker := newModelSettingsPicker(prompt, t.Context())
			require.Contains(t, picker.View(), "agy / gemini-pro-orchestrator")
			index := slices.Index(prompt.loaded().Options, "agy / gemini-4-carbon")
			require.NotEqual(t, -1, index)
			return index, nil
		case 3:
			require.Equal(t, []string{"medium", "high", "low", "xhigh", "max"}, prompt.Options)
			return 1, nil
		default:
			return 0, errModelSettingsBack
		}
	}
	code, _, errout := runOwner(t, "model-settings", nil, d)
	require.Zero(t, code, errout)
	for _, engine := range modelSettingsCLIEngines {
		log, err := os.ReadFile(filepath.Join(logs, engine))
		require.NoError(t, err)
		count := 1
		if engine == "agy" {
			count++ // independent save-time verification of a non-catalog model
		}
		require.Equal(t, strings.Repeat(home+"\n", count), string(log))
	}
}

func TestModelSettingsPickerShortTerminalWarnings(t *testing.T) {
	models := startModelSettingsModels(t.Context(), nil, func(ctx context.Context, engine string) ([]byte, error) {
		if engine != "codex" {
			return nil, errors.New("unavailable")
		}
		return fixtureModelList(ctx, engine)
	}, nil)
	<-models.ready
	models = models.engineer
	for _, height := range []int{4, 5, 6} {
		t.Run(strconv.Itoa(height), func(t *testing.T) {
			picker := newModelSettingsPicker(ModelSettingsPrompt{Title: "engineer / model", Filter: true, models: models}, t.Context())
			picker.Update(tea.WindowSizeMsg{Width: 120, Height: height})
			picker.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("gpt")})
			view := picker.View()
			require.Contains(t, view, "/ gpt")
			require.Contains(t, view, "Could not load claude models")
			require.Contains(t, view, "Could not load opencode models")
			require.Equal(t, height >= 5, strings.Contains(view, "Could not load agy models"))
			require.LessOrEqual(t, strings.Count(view, "\n")+1, height)
			require.Equal(t, height == 6, strings.Contains(view, "engineer / model"))
			assertPickerCursor(t, picker, "codex / gpt-6.2-sol")
			picker.Update(tea.KeyMsg{Type: tea.KeyEnter})
			require.Equal(t, "gpt-6.2-sol", models.choices[picker.selected].Model)
		})
	}
}

func TestModelSettingsPickerLongLabelsKeepOriginalValues(t *testing.T) {
	prefix := strings.Repeat("provider-", 14)
	model := prefix + "chosen\nmodel"
	effort := "high\r\npriority\tmode"
	list := fmt.Sprintf(`{"models":[
		{"slug":%q,"visibility":"list","supported_reasoning_levels":[{"effort":"low"}]},
		{"slug":%q,"visibility":"list","supported_reasoning_levels":[{"effort":%q}]}
	]}`, prefix+"other", model, effort)

	db := newSelectedStore(t)
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, modelSnapshot("", nil)), nil).Times(3)
	db.EXPECT().SetVerifiedModel(mock.Anything, "engineer", "codex", model, effort).Return(nil).Once()
	fetch := func(_ context.Context, engine string) ([]byte, error) {
		if engine == "codex" {
			return []byte(list), nil
		}
		return nil, errors.New("unavailable")
	}
	step := 0
	choose := func(prompt ModelSettingsPrompt) (int, error) {
		step++
		if prompt.models != nil {
			<-prompt.models.ready
		}
		picker := newModelSettingsPicker(prompt, t.Context())
		height := 7
		picker.Update(tea.WindowSizeMsg{Width: 80, Height: height})
		switch step {
		case 2:
			picker.Update(tea.KeyMsg{Type: tea.KeyDown})
			require.Contains(t, picker.View(), "alt+←/→ show full name")
			picker.Update(tea.KeyMsg{Type: tea.KeyRight, Alt: true})
			require.Contains(t, picker.View(), "other")
			picker.Update(tea.KeyMsg{Type: tea.KeyDown})
			require.NotContains(t, picker.View(), "chosen")
			picker.Update(tea.KeyMsg{Type: tea.KeyRight, Alt: true})
			require.Contains(t, picker.View(), `chosen\nmodel`)
			require.NotContains(t, picker.View(), "\nmodel")
		case 3:
			require.NotContains(t, picker.View(), `chosen\nmodel / effort`)
			for range 2 {
				picker.Update(tea.KeyMsg{Type: tea.KeyRight, Alt: true})
			}
			require.Contains(t, picker.View(), `chosen\nmodel / effort`)
			assertPickerCursor(t, picker, `high\r\npriority\tmode`)
		case 4:
			return -1, errModelSettingsBack
		}
		require.LessOrEqual(t, strings.Count(picker.View(), "\n")+1, height)
		picker.Update(tea.KeyMsg{Type: tea.KeyEnter})
		return picker.selected, picker.err
	}
	require.NoError(t, editModelSettings(t.Context(), db, fetch, nil, choose))
	require.Equal(t, 4, step)
}

func TestModelSettingsNameWindowKeepsSuffixAfterWideGrapheme(t *testing.T) {
	require.Equal(t, "…abcdef", modelSettingsNameWindow("ab界abcdef", 8, 3))
}

func TestModelSettingsPickerQuitWithoutSelection(t *testing.T) {
	pending := &modelSettingsModels{ready: make(chan struct{})}
	for _, prompt := range []ModelSettingsPrompt{
		{Title: "ROLE", Options: []string{"engineer"}, Quit: true},
		{Title: "engineer / model", Filter: true, models: pending},
		{Title: "engineer / model", Options: []string{"codex / fixture"}, Filter: true},
		{Title: "engineer / codex / fixture / effort", Options: []string{"medium"}},
	} {
		t.Run(prompt.Title, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			picker := newModelSettingsPicker(prompt, ctx)
			selected, err := picker.run(tea.WithInput(strings.NewReader("x")), tea.WithOutput(io.Discard),
				tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
					if _, ok := msg.(tea.KeyMsg); ok {
						return tea.Quit()
					}
					return msg
				}))
			require.NoError(t, ctx.Err())
			require.ErrorIs(t, err, errModelSettingsQuit)
			require.Equal(t, -1, selected)
		})
	}
}

func TestInteractiveModelSettingsReapsDiscoveryOnQuit(t *testing.T) {
	bin, pidsDir := t.TempDir(), t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SUSHISOUP_TEST_MODEL_PIDS", pidsDir)
	for _, engine := range modelSettingsCLIEngines {
		script := `#!/bin/sh
printf '%s\n' "$$" > "$SUSHISOUP_TEST_MODEL_PIDS/` + engine + `"
exec /bin/sleep 120
`
		require.NoError(t, os.WriteFile(filepath.Join(bin, engine), []byte(script), 0o700))
	}
	db, d := ownerDB(t, true)
	db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, modelSnapshot("", nil)), nil).Once()
	d.Environment = os.Environ()
	d.Home = func() (string, error) { return home, nil }
	d.Terminals = func() (bool, bool) { return true, true }
	pids := make(map[int]struct{})
	t.Cleanup(func() {
		for pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	d.SelectModelSetting = func(prompt ModelSettingsPrompt) (int, error) {
		require.True(t, prompt.Quit)
		timeout := time.NewTimer(10 * time.Second)
		defer timeout.Stop()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for _, engine := range modelSettingsCLIEngines {
			path := filepath.Join(pidsDir, engine)
			for {
				raw, _ := os.ReadFile(path)
				if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
					pids[pid] = struct{}{}
					break
				}
				select {
				case <-timeout.C:
					t.Fatalf("%s discovery did not start", engine)
				case <-ticker.C:
				}
			}
		}
		return -1, errModelSettingsQuit
	}
	code, _, errout := runOwner(t, "model-settings", nil, d)
	require.Zero(t, code, errout)
	require.Len(t, pids, len(modelSettingsCLIEngines))
	for pid := range pids {
		require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
		delete(pids, pid)
	}
}

func TestInteractiveModelSettingsSIGTERMCancelsDatabaseCall(t *testing.T) {
	const childScenario = "SUSHISOUP_TEST_MODEL_SETTINGS_SIGTERM"
	if scenario := os.Getenv(childScenario); scenario != "" {
		db, d := ownerDB(t, true)
		d.Terminals = func() (bool, bool) { return true, true }
		d.ModelList = fixtureModelList
		block := func(ctx context.Context, _ string, _ []string, _ ...func(*store.ModelSettingsSnapshot) error) (*store.ModelSettingsSnapshot, error) {
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if scenario == "show" {
			db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).RunAndReturn(block).Once()
		} else {
			db.EXPECT().ModelSettings(mock.Anything, "show", []string(nil)).Return(fixtureModelSettings(t, modelSnapshot("", nil)), nil).Once()
			db.EXPECT().ModelSettings(mock.Anything, "reset", []string{"engineer"}).RunAndReturn(block).Once()
			d.SelectModelSetting = func(prompt ModelSettingsPrompt) (int, error) {
				return 0, nil // open the first role, then select Reset to default
			}
		}
		code, _, errout := runOwner(t, "model-settings", nil, d)
		require.Equal(t, 1, code, errout)
		require.Contains(t, errout, "context canceled")
		return
	}

	// Keep SIGTERM isolated from the parent test runner.
	for _, scenario := range []string{"show", "reset"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInteractiveModelSettingsSIGTERMCancelsDatabaseCall$")
			cmd.Env = append(os.Environ(), childScenario+"="+scenario)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
		})
	}
}
