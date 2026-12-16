package agentrun

import (
	"context"
	"errors"
	"fmt"
	"github.com/uuta/sushisoup/internal/store"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// ModelSettingsPrompt describes one screen of the model settings picker.
type ModelSettingsPrompt struct {
	Title, Description string
	Options            []string
	Filter, Quit       bool
	Selected           int
	models             *modelSettingsModels
}

type modelRoleRow struct {
	Role, Engine, Model, Effort string
	Override                    bool
}

func modelRoleRows(snapshot *store.ModelSettingsSnapshot) []modelRoleRow {
	var rows []modelRoleRow
	for _, role := range snapshot.Roles {
		policy := role.Effective
		rows = append(rows, modelRoleRow{role.Role, policy.Engine, policy.Model, policy.Effort, role.Override != nil})
	}
	return rows
}

func rolePrompt(rows []modelRoleRow, message string) ModelSettingsPrompt {
	roleWidth, modelWidth := len("ROLE"), len("MODEL")
	for _, row := range rows {
		roleWidth = max(roleWidth, len(row.Role))
		modelWidth = max(modelWidth, len(row.Model))
	}
	format := fmt.Sprintf("%%-%ds  %%s %%-8s  %%-%ds  %%s", roleWidth, modelWidth)
	prompt := ModelSettingsPrompt{Title: fmt.Sprintf(format, "ROLE", " ", "ENGINE", "MODEL", "EFFORT"), Description: message, Quit: true}
	for _, row := range rows {
		mark := " "
		if row.Override {
			mark = "*"
		}
		prompt.Options = append(prompt.Options, fmt.Sprintf(format, row.Role, mark, row.Engine, row.Model, row.Effort))
	}
	return prompt
}

type modelSettingChoice struct {
	Engine string
	ModelChoice
}

var modelSettingsEngines = [...]string{"codex", "claude", "opencode", "agy", "sakana"}

type modelSettingsModels struct {
	ready       chan struct{}
	choices     []modelSettingChoice
	options     []string
	description string
	engineer    *modelSettingsModels
}

func startModelSettingsModels(ctx context.Context, catalog []*store.CatalogModel, fetch modelListFetch, wait func(time.Duration)) *modelSettingsModels {
	models := &modelSettingsModels{ready: make(chan struct{})}
	models.engineer = &modelSettingsModels{ready: models.ready}
	type engineResult struct {
		choices []ModelChoice
		err     error
	}
	var results [len(modelSettingsEngines)]engineResult
	var group sync.WaitGroup
	for i, engine := range modelSettingsEngines {
		group.Go(func() {
			results[i].choices, results[i].err = ModelChoices(ctx, engine, catalog, fetch, wait)
		})
	}
	go func() {
		group.Wait()
		for _, view := range []*modelSettingsModels{models, models.engineer} {
			view.choices = []modelSettingChoice{{}} // reset always comes first
			view.options = []string{"Reset to default"}
			var messages []string
			for i, result := range results {
				engine := modelSettingsEngines[i]
				switch {
				case view == models.engineer && engine == "sakana":
					continue
				case result.err != nil && engine == "sakana":
					messages = append(messages, result.err.Error())
					continue
				case result.err != nil:
					messages = append(messages, "Could not load "+engine+" models")
					continue
				}
				for _, choice := range result.choices {
					view.choices = append(view.choices, modelSettingChoice{engine, choice})
					view.options = append(view.options, engine+" / "+choice.Model)
				}
			}
			view.description = strings.Join(messages, "\n")
		}
		close(models.ready)
	}()
	return models
}

func (p ModelSettingsPrompt) loaded() ModelSettingsPrompt {
	p.Options, p.Description = p.models.options, p.models.description
	p.models = nil
	return p
}

func saveModelSetting(ctx context.Context, db Store, role string, choice modelSettingChoice, effort string, fetch modelListFetch, wait func(time.Duration)) string {
	var err error
	if choice.Engine == "" {
		_, err = db.ModelSettings(ctx, "reset", []string{role})
	} else {
		err = setModel(ctx, db, role, choice.Engine, choice.Model, effort, fetch, wait)
	}
	if err != nil {
		return "Could not save: " + err.Error()
	}
	return ""
}

var (
	errModelSettingsBack = errors.New("model settings back")
	errModelSettingsQuit = errors.New("model settings picker ended without a selection")
)

func editModelSettings(ctx context.Context, db Store, fetch modelListFetch, wait func(time.Duration), choose func(ModelSettingsPrompt) (int, error)) error {
	// show has committed before fetching models or rendering any screen.
	snapshot, err := db.ModelSettings(ctx, "show", nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	models := startModelSettingsModels(ctx, snapshot.Catalog, fetch, wait)
	defer func() {
		cancel()
		<-models.ready // Join discovery while its CLI commands can still be reaped.
	}()
	message, selected := "", 0
	for {
		rows := modelRoleRows(snapshot)
		prompt := rolePrompt(rows, message)
		prompt.Selected = selected
		selected, err = choose(prompt)
		if errors.Is(err, errModelSettingsBack) {
			return nil
		}
		if err != nil {
			return err
		}
		message, err = editModelRole(ctx, db, rows[selected].Role, models, fetch, wait, choose)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		snapshot, err = db.ModelSettings(ctx, "show", nil)
		if err != nil {
			return err
		}
	}
}

func editModelRole(ctx context.Context, db Store, role string, models *modelSettingsModels, fetch modelListFetch, wait func(time.Duration), choose func(ModelSettingsPrompt) (int, error)) (string, error) {
	if role == "engineer" {
		models = models.engineer
	}
	prompt := ModelSettingsPrompt{Title: role + " / model", Filter: true, models: models}
	for {
		selected, err := choose(prompt)
		if errors.Is(err, errModelSettingsBack) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		<-models.ready // A successful selection requires the loaded options.
		choice := models.choices[selected]
		effort := ""
		if choice.Engine != "" {
			index, err := choose(ModelSettingsPrompt{Title: role + " / " + choice.Engine + " / " + choice.Model + " / effort", Options: choice.Efforts})
			if errors.Is(err, errModelSettingsBack) {
				continue
			}
			if err != nil {
				return "", err
			}
			effort = choice.Efforts[index]
		}
		return saveModelSetting(ctx, db, role, choice, effort, fetch, wait), nil
	}
}

func selectModelSetting(ctx context.Context, prompt ModelSettingsPrompt, input io.Reader, output io.Writer) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	picker := newModelSettingsPicker(prompt, ctx)
	return picker.run(tea.WithInput(input), tea.WithOutput(output))
}

func (m *modelSettingsPicker) run(options ...tea.ProgramOption) (int, error) {
	_, err := tea.NewProgram(m, append(options, tea.WithContext(m.ctx), tea.WithoutSignalHandler())...).Run()
	switch {
	case m.ctx.Err() != nil:
		return -1, errModelSettingsQuit
	case err != nil:
		return -1, err
	case m.err != nil:
		return -1, m.err
	case m.selected >= 0:
		return m.selected, nil
	default:
		return -1, errModelSettingsQuit
	}
}

type modelSettingsReady struct{}

type modelSettingsPicker struct {
	prompt ModelSettingsPrompt
	ctx    context.Context
	filter textinput.Model

	matches       []int
	cursor, first int
	nameOffset    int
	width, height int
	notice        string
	selected      int
	err           error
	done          bool
}

func newModelSettingsPicker(prompt ModelSettingsPrompt, ctx context.Context) *modelSettingsPicker {
	if prompt.models != nil {
		select {
		case <-prompt.models.ready:
			prompt = prompt.loaded()
		default:
		}
	}
	picker := &modelSettingsPicker{
		prompt: prompt, ctx: ctx, filter: textinput.New(),
		width: 80, height: 24, cursor: prompt.Selected, selected: -1,
	}
	picker.filter.Prompt = "/ "
	picker.filter.Placeholder = "Filter models"
	picker.filter.Width = picker.width - len(picker.filter.Prompt)
	if prompt.Filter {
		picker.filter.Focus()
	}
	picker.refilter()
	picker.keepVisible()
	return picker
}

func (m *modelSettingsPicker) Init() tea.Cmd {
	if m.prompt.models != nil {
		ready := m.prompt.models.ready
		return func() tea.Msg {
			select {
			case <-ready:
				return modelSettingsReady{}
			case <-m.ctx.Done():
				return nil
			}
		}
	}
	if m.prompt.Filter {
		return textinput.Blink
	}
	return nil
}

func (m *modelSettingsPicker) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(1, msg.Width), max(1, msg.Height)
		m.filter.Width = max(1, m.width-len(m.filter.Prompt))
		m.nameOffset = min(m.nameOffset, m.maxNameOffset())
	case modelSettingsReady:
		m.prompt = m.prompt.loaded()
		m.refilter()
		cmd = textinput.Blink
	case tea.KeyMsg:
		cmd = m.updateKey(msg)
	default:
		if m.prompt.Filter && m.prompt.models == nil {
			cmd = m.updateFilter(msg)
		}
	}
	m.keepVisible()
	return m, cmd
}

func (m *modelSettingsPicker) updateKey(msg tea.KeyMsg) tea.Cmd {
	pressed := msg.String()
	if pressed == "esc" || pressed == "ctrl+c" || (m.prompt.Quit && pressed == "q") {
		m.err, m.done = errModelSettingsBack, true
		return tea.Quit
	}
	if m.prompt.models != nil {
		return nil
	}
	m.notice = ""
	before := m.cursor
	defer func() {
		if m.cursor != before {
			m.nameOffset = 0
		}
	}()
	switch {
	case pressed == "enter" || pressed == "tab":
		if len(m.matches) == 0 {
			m.notice = "Choose an option"
			return nil
		}
		m.selected, m.done = m.matches[m.cursor], true
		return tea.Quit
	case slices.Contains([]string{"up", "ctrl+k", "ctrl+p"}, pressed) || (!m.prompt.Filter && pressed == "k"):
		m.move(-1)
	case slices.Contains([]string{"down", "ctrl+j", "ctrl+n"}, pressed) || (!m.prompt.Filter && pressed == "j"):
		m.move(1)
	case pressed == "alt+left":
		m.nameOffset = max(0, m.nameOffset-m.namePageWidth())
	case pressed == "alt+right":
		m.nameOffset = min(m.nameOffset+m.namePageWidth(), m.maxNameOffset())
	case pressed == "ctrl+u":
		m.cursor = max(0, m.cursor-m.optionHeight()/2)
	case pressed == "ctrl+d":
		m.cursor = max(0, min(len(m.matches)-1, m.cursor+m.optionHeight()/2))
	case !m.prompt.Filter && (pressed == "home" || pressed == "g"):
		m.cursor = 0
	case !m.prompt.Filter && (pressed == "end" || pressed == "G"):
		m.cursor = max(0, len(m.matches)-1)
	case m.prompt.Filter:
		return m.updateFilter(msg)
	}
	return nil
}

func (m *modelSettingsPicker) move(delta int) {
	if count := len(m.matches); count > 0 {
		m.cursor = (m.cursor + delta + count) % count
	}
}

func (m *modelSettingsPicker) updateFilter(msg tea.Msg) tea.Cmd {
	before := m.filter.Value()
	var cmd tea.Cmd
	m.filter, cmd = m.filter.Update(msg)
	if m.filter.Value() != before {
		m.refilter()
		m.nameOffset = 0
	}
	return cmd
}

func (m *modelSettingsPicker) refilter() {
	query := strings.ToLower(m.filter.Value())
	m.matches = m.matches[:0]
	for i, label := range m.prompt.Options {
		if query == "" || strings.Contains(strings.ToLower(label), query) {
			m.matches = append(m.matches, i)
		}
	}
	m.cursor = max(0, min(m.cursor, len(m.matches)-1))
}

func (m *modelSettingsPicker) headerHeight() int {
	lines := 1
	if m.prompt.Filter {
		lines++
	}
	if m.prompt.Description != "" {
		lines += strings.Count(m.prompt.Description, "\n") + 1
	}
	return lines
}

func (m *modelSettingsPicker) optionHeight() int {
	// Give up the help footer before dropping a warning or the cursor row.
	return max(1, m.height-m.headerHeight()-1)
}

func modelSettingsDisplayLabel(value string) string {
	if strings.IndexFunc(value, func(r rune) bool { return r == '\\' || unicode.IsControl(r) }) < 0 {
		return value
	}
	quoted := strconv.QuoteToGraphic(value)
	return quoted[1 : len(quoted)-1]
}

func (m *modelSettingsPicker) namePageWidth() int {
	// Keep a column of overlap after the cursor and truncation markers.
	return max(1, m.width-5)
}

func (m *modelSettingsPicker) maxNameOffset() int {
	if m.prompt.Quit {
		return 0 // The role table uses stable, short role names.
	}
	width := ansi.StringWidth(modelSettingsDisplayLabel(m.prompt.Title)) - m.width
	if len(m.matches) > 0 {
		name := modelSettingsDisplayLabel(m.prompt.Options[m.matches[m.cursor]])
		width = max(width, ansi.StringWidth(name)-max(0, m.width-2))
	}
	if width > 0 {
		return width + 1 // Room for the leading ellipsis on the last page.
	}
	return 0
}

func modelSettingsNameWindow(label string, width, offset int) string {
	total := ansi.StringWidth(label)
	if offset == 0 || total <= width || width < 2 {
		return ansi.Truncate(label, width, "…")
	}
	last := total - (width - 1)
	if offset < last {
		return ansi.Truncate(ansi.TruncateLeft(label, offset, "…"), width, "…")
	}
	// Cutting inside a wide grapheme can return an extra column. Advance to
	// its boundary on the last page so the distinguishing suffix stays visible.
	for offset = last; ; offset++ {
		suffix := ansi.TruncateLeft(label, offset, "…")
		if ansi.StringWidth(suffix) <= width {
			return suffix
		}
	}
}

func (m *modelSettingsPicker) keepVisible() {
	height := m.optionHeight()
	m.first = min(m.first, max(0, len(m.matches)-height))
	// Scroll only when the cursor leaves the visible rows.
	m.first = max(m.cursor-height+1, min(m.cursor, m.first))
}

func (m *modelSettingsPicker) View() string {
	if m.done {
		return ""
	}
	title := modelSettingsNameWindow(modelSettingsDisplayLabel(m.prompt.Title), m.width, m.nameOffset)
	lines := []string{title}
	if m.prompt.models != nil {
		lines = append(lines, "Loading models…")
		lines = lines[len(lines)-min(len(lines), m.height):]
	} else {
		// Reserve the selected row and live filter before fitting warnings.
		budget := m.height - 1
		warningBudget := budget
		if m.prompt.Filter && budget > 0 {
			lines = append(lines, m.filter.View())
			warningBudget--
		}
		var warnings []string
		if m.prompt.Description != "" {
			warnings = strings.Split(m.prompt.Description, "\n")
			warnings = warnings[:min(len(warnings), warningBudget)]
		}
		header := budget - len(warnings)
		lines = append(lines[max(0, len(lines)-header):], warnings...)
		end := min(len(m.matches), m.first+m.optionHeight())
		for i := m.first; i < end; i++ {
			prefix, offset := "  ", 0
			if i == m.cursor {
				prefix, offset = "> ", m.nameOffset
			}
			label := modelSettingsDisplayLabel(m.prompt.Options[m.matches[i]])
			lines = append(lines, prefix+modelSettingsNameWindow(label, m.width-len(prefix), offset))
		}
		if m.notice != "" {
			lines = append(lines, m.notice)
		} else if len(m.matches) == 0 {
			lines = append(lines, "No matches")
		}
	}
	if len(lines) < m.height {
		back := "esc/ctrl+c"
		if m.prompt.Quit {
			back += "/q"
		}
		help := "↑/↓ move • enter select • " + back + " back / quit"
		if m.maxNameOffset() > 0 {
			help = "alt+←/→ show full name • " + help
		}
		lines = append(lines, help)
	}
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, m.width, "")
	}
	return strings.Join(lines, "\n")
}
