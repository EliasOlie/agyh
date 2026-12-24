// Package tui is agyh's interactive browser: type to search every agent's
// history, Enter to read a session, Ctrl+O to resume it, Ctrl+P to save it
// into a project.
package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aymanbagabas/go-osc52/v2"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/EliasOlie/agyh/internal/colors"
	"github.com/EliasOlie/agyh/internal/hook"
	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/source"
	"github.com/EliasOlie/agyh/internal/store"
)

// Result is what the user chose before leaving the TUI.
type Result struct {
	Resume *model.Session
	New    *NewSession
}

// NewSession is a session to start (ctrl+n): agent, workspace, optional
// first prompt, and the project it should join.
type NewSession struct {
	Agent, Dir, Prompt, Project string
}

type mode int

const (
	modeList mode = iota
	modeDetail
	modeProject  // typing a project name to save the selected session into
	modeProjects // picking a project to browse (ctrl+g)
	modeNew      // starting a new session (ctrl+n)
)

// allAgents is the Tab cycle; agents with no indexed session are skipped.
var allAgents = []string{"agy", "claude", "codex"}

// debounce is how long typing must pause before a search runs.
const debounce = 120 * time.Millisecond

// Options configures the browser.
type Options struct {
	Query   string
	Project string
	// Here is the project folder agyh was opened in ("" = none): its sessions
	// come first.
	Here string
	// Remote describes chat channels for the footer, e.g. "telegram ✓  whatsapp ✗".
	// Empty means none is connected, and the footer shows how to connect one.
	Remote string
	// Workspaces are the configured workspaces, offered when starting a session.
	Workspaces []string
}

type debounceMsg struct{ seq int }

type resultsMsg struct {
	seq int
	results
}

type results struct {
	hits   []store.Hit
	here   int // the first ones, from the folder agyh was opened in
	hidden int // started by agents, left out
	err    error
}

// Who started the sessions shown (ctrl+t cycles).
const (
	showYours = iota
	showAgents
	showAll
	showModes
)

var (
	accent    = lipgloss.AdaptiveColor{Light: "#5A3FD6", Dark: "#A78BFA"}
	muted     = lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"}
	titleSt   = lipgloss.NewStyle().Bold(true).Foreground(accent)
	mutedSt   = lipgloss.NewStyle().Foreground(muted)
	selSt     = lipgloss.NewStyle().Bold(true)
	userSt    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.AdaptiveColor{Light: "#B45309", Dark: "#FBBF24"})
	agentSt   = lipgloss.NewStyle().Bold(true).Foreground(accent)
	statusSt  = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#047857", Dark: "#34D399"})
	agentTags = map[string]lipgloss.Style{
		"agy":    lipgloss.NewStyle().Foreground(lipgloss.Color("#60A5FA")),
		"claude": lipgloss.NewStyle().Foreground(lipgloss.Color("#F59E0B")),
		"codex":  lipgloss.NewStyle().Foreground(lipgloss.Color("#10B981")),
	}
)

type Model struct {
	ctx     context.Context
	st      *store.Store
	project string
	remote  string
	agents  []string // "" (all) + agents that have sessions
	seq     int      // latest search request; older results are dropped
	loading bool

	search textinput.Model
	prompt textinput.Model
	view   viewport.Model
	mode   mode
	agent  int
	folder string // Options.Here
	show   int
	results
	cursor  int
	offset  int
	width   int
	height  int
	status  string
	result  Result
	current *store.Hit

	colors     map[string]string // project -> stored color ("" = derived)
	projects   []store.Project   // modeProjects
	projCursor int               // 0 = all sessions, i = projects[i-1]
	projAction string            // "", "rename", "merge" or "delete" on the selected project

	newAgents  []string // agents installed on this machine
	newAgent   int
	newDirs    []string
	newDir     int
	newPrompt  textinput.Model
	workspaces []string
}

// New builds the TUI.
func New(ctx context.Context, st *store.Store, o Options) *Model {
	in := textinput.New()
	in.Placeholder = "search every session (accents and case ignored)…"
	in.Prompt = "🔎 "
	in.SetValue(o.Query)
	in.Focus()
	pr := textinput.New()
	pr.Prompt = "project: "
	pr.Placeholder = "name (created if new)"
	np := textinput.New()
	np.Prompt = "prompt: "
	np.Placeholder = "optional first message (empty just opens the agent)"
	m := &Model{ctx: ctx, st: st, project: o.Project, folder: o.Here, remote: o.Remote, search: in, prompt: pr, newPrompt: np,
		view: viewport.New(80, 20), agents: availableAgents(ctx, st), workspaces: o.Workspaces}
	m.colors, _ = st.ProjectColors(ctx)
	m.refresh()
	return m
}

// projectStyle colors a project consistently with the CLI and chat.
func (m *Model) projectStyle(name string) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(lipgloss.Color(colors.For(name, m.colors[name]).Hex))
}

// lookPath finds agent CLIs (replaceable in tests).
var lookPath = exec.LookPath

// installedAgents lists agents whose CLI is on PATH, claude first.
func installedAgents() []string {
	var out []string
	for _, name := range []string{"claude", "agy", "codex"} {
		if src := source.ByName(name); src != nil {
			if _, err := lookPath(src.Start("")[0]); err == nil {
				out = append(out, name)
			}
		}
	}
	return out
}

func availableAgents(ctx context.Context, st *store.Store) []string {
	out := []string{""}
	counts, err := st.Count(ctx)
	for _, a := range allAgents {
		if err != nil || counts[a] > 0 {
			out = append(out, a)
		}
	}
	return out
}

// Run starts the program and returns the user's choice.
func Run(ctx context.Context, st *store.Store, o Options) (Result, error) {
	m := New(ctx, st, o)
	final, err := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx)).Run()
	if err != nil {
		return Result{}, err
	}
	return final.(*Model).result, nil
}

func (m *Model) Init() tea.Cmd { return textinput.Blink }

func (m *Model) filter() store.Filter {
	return store.Filter{Agent: m.agents[m.agent], Project: m.project, Limit: 100, IncludeSubs: m.project != "",
		HideAgents: m.show == showYours && m.project == "", OnlyAgents: m.show == showAgents}
}

// query lists or searches, the folder agyh was opened in first.
func (m *Model) query(q string, f store.Filter) (r results) {
	find := func(f store.Filter) []store.Hit {
		if r.err != nil {
			return nil
		}
		var hits []store.Hit
		if strings.TrimSpace(q) == "" {
			hits, r.err = m.st.List(m.ctx, f)
		} else {
			hits, r.err = m.st.Search(m.ctx, q, f)
		}
		return hits
	}
	if m.folder != "" && f.Project == "" {
		in := f
		in.Under, f.NotUnder = m.folder, m.folder
		r.hits = find(in)
		r.here = len(r.hits)
	}
	r.hits = append(r.hits, find(f)...)
	if r.err == nil {
		f.NotUnder = ""
		r.hidden, r.err = m.st.HiddenAgents(m.ctx, q, f)
	}
	return r
}

// refresh queries synchronously (startup, after saving to a project).
func (m *Model) refresh() {
	m.seq++
	m.apply(m.query(m.search.Value(), m.filter()))
}

func (m *Model) apply(r results) {
	m.results, m.loading = r, false
	if m.cursor >= len(m.hits) {
		m.cursor = max(len(m.hits)-1, 0)
	}
	m.clampOffset()
}

// scheduleSearch waits for typing to pause, then searches off the UI goroutine.
func (m *Model) scheduleSearch(wait time.Duration) tea.Cmd {
	m.seq++
	m.loading = true
	seq := m.seq
	if wait == 0 {
		return m.searchNow(seq)
	}
	return tea.Tick(wait, func(time.Time) tea.Msg { return debounceMsg{seq: seq} })
}

func (m *Model) searchNow(seq int) tea.Cmd {
	q, f := m.search.Value(), m.filter()
	return func() tea.Msg {
		return resultsMsg{seq: seq, results: m.query(q, f)}
	}
}

func (m *Model) listHeight() int { return max(m.height-7, 3) }

// rows that fit: two lines each, and one for the line between "here" and the rest.
func (m *Model) rows() int {
	h := m.listHeight()
	if m.divided() {
		h--
	}
	return max(h/2, 1)
}

func (m *Model) divided() bool { return m.here > 0 && m.here < len(m.hits) }

func (m *Model) clampOffset() {
	h := m.rows()
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+h {
		m.offset = m.cursor - h + 1
	}
	m.offset = max(m.offset, 0)
}

func (m *Model) selected() *store.Hit {
	if m.cursor < 0 || m.cursor >= len(m.hits) {
		return nil
	}
	return &m.hits[m.cursor]
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.search.Width = max(msg.Width-6, 10)
		m.view.Width, m.view.Height = msg.Width, max(msg.Height-5, 3)
		if m.mode == modeDetail && m.current != nil {
			m.view.SetContent(m.renderDetail(*m.current))
		}
		m.clampOffset()
		return m, nil
	case debounceMsg:
		if msg.seq != m.seq {
			return m, nil // the user kept typing
		}
		return m, m.searchNow(msg.seq)
	case resultsMsg:
		if msg.seq == m.seq {
			m.apply(msg.results)
		}
		return m, nil
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		switch m.mode {
		case modeDetail:
			return m.updateDetail(msg)
		case modeProject:
			return m.updateProject(msg)
		case modeProjects:
			return m.updateProjects(msg)
		case modeNew:
			return m.updateNew(msg)
		}
		return m.updateList(msg)
	}
	return m, nil
}

func (m *Model) updateList(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		if m.search.Value() != "" {
			m.search.SetValue("")
			m.cursor, m.offset = 0, 0
			return m, m.scheduleSearch(0)
		}
		return m, tea.Quit
	case "up", "ctrl+k":
		m.cursor = max(m.cursor-1, 0)
	case "down", "ctrl+j":
		m.cursor = min(m.cursor+1, max(len(m.hits)-1, 0))
	case "pgup":
		m.cursor = max(m.cursor-m.rows(), 0)
	case "pgdown":
		m.cursor = min(m.cursor+m.rows(), max(len(m.hits)-1, 0))
	case "tab", "shift+tab":
		if len(m.agents) <= 2 {
			return m, nil // only one agent has sessions: nothing to cycle
		}
		step := 1
		if msg.String() == "shift+tab" {
			step = len(m.agents) - 1
		}
		m.agent = (m.agent + step) % len(m.agents)
		m.cursor, m.offset = 0, 0
		return m, m.scheduleSearch(0)
	case "enter":
		if h := m.selected(); h != nil {
			m.openDetail(*h)
		}
	case "ctrl+o":
		return m.resume()
	case "ctrl+p":
		return m.askProject()
	case "ctrl+g":
		return m.openProjects()
	case "ctrl+n":
		return m.openNew()
	case "ctrl+t":
		if m.project != "" {
			return m, nil // a project shows everything saved in it
		}
		m.show = (m.show + 1) % showModes
		m.cursor, m.offset = 0, 0
		return m, m.scheduleSearch(0)
	case "ctrl+y":
		m.copyID()
	default:
		var cmd tea.Cmd
		before := m.search.Value()
		m.search, cmd = m.search.Update(msg)
		if m.search.Value() != before {
			m.cursor, m.offset = 0, 0
			return m, tea.Batch(cmd, m.scheduleSearch(debounce))
		}
		return m, cmd
	}
	m.clampOffset()
	return m, nil
}

func (m *Model) updateDetail(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q", "backspace":
		m.mode = modeList
		return m, nil
	case "enter", "r", "ctrl+o":
		return m.resume()
	case "p", "ctrl+p":
		return m.askProject()
	case "y", "ctrl+y":
		m.copyID()
		return m, nil
	}
	var cmd tea.Cmd
	m.view, cmd = m.view.Update(msg)
	return m, cmd
}

func (m *Model) updateProject(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.search.Focus()
		return m, nil
	case "tab":
		m.prompt.SetValue(m.completeProject(m.prompt.Value()))
		m.prompt.CursorEnd()
		return m, nil
	case "enter":
		name := strings.TrimSpace(m.prompt.Value())
		var sim *store.ErrSimilarProject
		if err := m.st.CheckNewProject(m.ctx, name); errors.As(err, &sim) {
			m.prompt.SetValue(sim.Existing)
			m.prompt.CursorEnd()
			m.status = fmt.Sprintf("%s looks like the existing %s: enter to use it (or create %s with agyh project new --force)", name, sim.Existing, name)
			return m, nil
		}
		if h := m.current; h != nil && name != "" {
			if err := m.st.AddToProject(m.ctx, name, h.Session, ""); err != nil {
				m.status = "✗ " + err.Error()
			} else {
				m.status = fmt.Sprintf("✓ saved %s into %s", h.ShortID(), name)
				m.colors, _ = m.st.ProjectColors(m.ctx)
				m.refresh()
			}
		}
		m.mode = modeList
		m.search.Focus()
		return m, nil
	}
	var cmd tea.Cmd
	m.prompt, cmd = m.prompt.Update(msg)
	return m, cmd
}

// openProjects lists projects to browse; enter scopes the browser to one.
func (m *Model) openProjects() (tea.Model, tea.Cmd) {
	ps, err := m.st.Projects(m.ctx)
	if err != nil {
		m.status = "✗ " + err.Error()
		return m, nil
	}
	m.projects, m.projCursor = ps, 0
	for i, p := range ps {
		if p.Name == m.project {
			m.projCursor = i + 1
		}
	}
	m.mode = modeProjects
	return m, nil
}

func (m *Model) selectedProject() *store.Project {
	if m.projCursor < 1 || m.projCursor > len(m.projects) {
		return nil
	}
	return &m.projects[m.projCursor-1]
}

// reloadProjects refreshes the picker after a change, keeping the cursor near.
func (m *Model) reloadProjects() {
	m.projects, _ = m.st.Projects(m.ctx)
	m.colors, _ = m.st.ProjectColors(m.ctx)
	m.projCursor = min(m.projCursor, len(m.projects))
	m.refresh()
}

func (m *Model) updateProjectAction(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.selectedProject()
	if p == nil {
		m.projAction = ""
		return m, nil
	}
	if m.projAction == "delete" {
		if strings.ToLower(msg.String()) == "y" {
			if err := m.st.DeleteProject(m.ctx, p.Name); err != nil {
				m.status = "✗ " + err.Error()
			} else {
				m.status = fmt.Sprintf("✓ deleted %s (its %d sessions are kept)", p.Name, p.Sessions)
				if m.project == p.Name {
					m.project = ""
				}
			}
			m.reloadProjects()
		}
		m.projAction = ""
		return m, nil
	}
	switch msg.String() {
	case "esc":
		m.projAction = ""
		return m, nil
	case "tab":
		m.prompt.SetValue(m.completeProject(m.prompt.Value()))
		m.prompt.CursorEnd()
		return m, nil
	case "enter":
		target := strings.TrimSpace(m.prompt.Value())
		var err error
		switch {
		case target == "" || target == p.Name:
		case m.projAction == "rename":
			if err = m.st.RenameProject(m.ctx, p.Name, target); err == nil {
				m.status = fmt.Sprintf("✓ renamed %s to %s", p.Name, target)
				if m.project == p.Name {
					m.project = target
				}
			}
		case m.projAction == "merge":
			var n int
			if n, err = m.st.MergeProjects(m.ctx, p.Name, target); err == nil {
				m.status = fmt.Sprintf("✓ moved %d sessions from %s into %s; %s deleted", n, p.Name, target, p.Name)
				if m.project == p.Name {
					m.project = target
				}
			}
		}
		if err != nil {
			m.status = "✗ " + err.Error()
		}
		m.projAction = ""
		m.reloadProjects()
		return m, nil
	}
	var cmd tea.Cmd
	m.prompt, cmd = m.prompt.Update(msg)
	return m, cmd
}

// completeProject completes a prefix to an existing project name (tab).
func (m *Model) completeProject(prefix string) string {
	ps := m.projects
	if ps == nil {
		ps, _ = m.st.Projects(m.ctx)
	}
	key := store.ProjectKey(prefix)
	for _, p := range ps {
		if strings.HasPrefix(strings.ToLower(p.Name), strings.ToLower(prefix)) ||
			(key != "" && strings.HasPrefix(store.ProjectKey(p.Name), key)) {
			return p.Name
		}
	}
	return prefix
}

func (m *Model) updateProjects(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.projAction != "" {
		return m.updateProjectAction(msg)
	}
	switch msg.String() {
	case "r", "m":
		if p := m.selectedProject(); p != nil {
			m.projAction = map[string]string{"r": "rename", "m": "merge"}[msg.String()]
			m.prompt.Prompt = map[string]string{"r": "rename to: ", "m": "merge into: "}[msg.String()]
			m.prompt.Placeholder = "project name · tab completes"
			m.prompt.SetValue("")
			m.prompt.Focus()
			return m, textinput.Blink
		}
		return m, nil
	case "d", "delete":
		if m.selectedProject() != nil {
			m.projAction = "delete"
		}
		return m, nil
	case "c":
		if p := m.selectedProject(); p != nil {
			next := colors.Palette[0].Name
			cur := colors.For(p.Name, p.Color).Name
			for i, c := range colors.Palette {
				if c.Name == cur {
					next = colors.Palette[(i+1)%len(colors.Palette)].Name
				}
			}
			if err := m.st.SetProjectColor(m.ctx, p.Name, next); err != nil {
				m.status = "✗ " + err.Error()
			}
			m.reloadProjects()
		}
		return m, nil
	}
	switch msg.String() {
	case "esc", "q", "ctrl+g":
		m.mode = modeList
	case "up", "ctrl+k":
		m.projCursor = max(m.projCursor-1, 0)
	case "down", "ctrl+j":
		m.projCursor = min(m.projCursor+1, len(m.projects))
	case "enter":
		m.project = ""
		if m.projCursor > 0 {
			m.project = m.projects[m.projCursor-1].Name
		}
		m.mode = modeList
		m.cursor, m.offset = 0, 0
		m.refresh()
	}
	return m, nil
}

// openNew prepares a new session: the installed agents, and workspaces to
// choose from (the selected session's, the current directory, recent ones in
// view, then the configured ones).
func (m *Model) openNew() (tea.Model, tea.Cmd) {
	m.newAgents = installedAgents()
	if len(m.newAgents) == 0 {
		m.status = "✗ no agent CLI (claude, agy, codex) found in PATH"
		return m, nil
	}
	m.newAgent = 0
	if h := m.selected(); h != nil {
		for i, a := range m.newAgents {
			if a == h.Agent {
				m.newAgent = i
			}
		}
	}
	seen := map[string]bool{}
	var dirs []string
	add := func(d string) {
		if d == "" || seen[d] {
			return
		}
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	if h := m.selected(); h != nil {
		add(h.Workspace)
	}
	if wd, err := os.Getwd(); err == nil {
		add(wd)
	}
	for _, h := range m.hits {
		if len(dirs) >= 6 {
			break
		}
		add(h.Workspace)
	}
	for _, w := range m.workspaces {
		add(w)
	}
	m.newDirs, m.newDir = dirs, 0
	m.newPrompt.SetValue("")
	m.newPrompt.Focus()
	m.mode = modeNew
	return m, textinput.Blink
}

func (m *Model) updateNew(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.search.Focus()
		return m, nil
	case "tab":
		m.newAgent = (m.newAgent + 1) % len(m.newAgents)
		return m, nil
	case "shift+tab":
		m.newAgent = (m.newAgent + len(m.newAgents) - 1) % len(m.newAgents)
		return m, nil
	case "up", "ctrl+k":
		if len(m.newDirs) > 0 {
			m.newDir = (m.newDir + len(m.newDirs) - 1) % len(m.newDirs)
		}
		return m, nil
	case "down", "ctrl+j":
		if len(m.newDirs) > 0 {
			m.newDir = (m.newDir + 1) % len(m.newDirs)
		}
		return m, nil
	case "enter":
		dir := ""
		if len(m.newDirs) > 0 {
			dir = m.newDirs[m.newDir]
		}
		m.result.New = &NewSession{Agent: m.newAgents[m.newAgent], Dir: dir,
			Prompt: strings.TrimSpace(m.newPrompt.Value()), Project: m.project}
		return m, tea.Quit
	}
	var cmd tea.Cmd
	m.newPrompt, cmd = m.newPrompt.Update(msg)
	return m, cmd
}

func (m *Model) viewProjects() string {
	var sb strings.Builder
	sb.WriteString(titleSt.Render("Projects") + mutedSt.Render(fmt.Sprintf("  %d", len(m.projects))) + "\n\n")
	row := func(i int, text string) {
		marker := "  "
		if i == m.projCursor {
			marker = titleSt.Render("▸ ")
		}
		sb.WriteString(marker + text + "\n")
	}
	row(0, selSt.Render("All sessions"))
	for i, p := range m.projects {
		dot := m.projectStyle(p.Name).Bold(true).Render("● " + p.Name)
		info := fmt.Sprintf("  %d sessions · %s", p.Sessions, ago(p.LastActive))
		if p.Description != "" {
			info += " · " + model.Truncate(p.Description, max(m.width-40, 10))
		}
		row(i+1, dot+mutedSt.Render(info))
	}
	if len(m.projects) == 0 {
		sb.WriteString("\n" + mutedSt.Render("  no projects yet · ctrl+p on a session saves it into one") + "\n")
	}
	if p := m.selectedProject(); p != nil && m.projAction != "" {
		sb.WriteString("\n")
		if m.projAction == "delete" {
			sb.WriteString(selSt.Render(fmt.Sprintf("Delete project %s? Its %d sessions are kept. (y/N)", p.Name, p.Sessions)) + "\n")
		} else {
			sb.WriteString(m.prompt.View() + "\n")
		}
	}
	if m.status != "" {
		sb.WriteString("\n" + statusSt.Render(m.status))
	}
	sb.WriteString("\n" + mutedSt.Render("↑/↓ · enter browse · r rename · m merge into… · d delete · c color · esc back"))
	return sb.String()
}

func (m *Model) viewNew() string {
	var sb strings.Builder
	sb.WriteString(titleSt.Render("New session") + "\n\n")
	var agents []string
	for i, a := range m.newAgents {
		label := " " + a + " "
		if i == m.newAgent {
			agents = append(agents, agentTags[a].Bold(true).Reverse(true).Render(label))
		} else {
			agents = append(agents, mutedSt.Render(label))
		}
	}
	sb.WriteString("agent      " + strings.Join(agents, " ") + mutedSt.Render("   tab to change") + "\n")
	dir := "(current directory)"
	if len(m.newDirs) > 0 {
		dir = hook.ShortenHome(m.newDirs[m.newDir])
	}
	sb.WriteString("workspace  " + selSt.Render(dir) + mutedSt.Render(fmt.Sprintf("   ↑/↓ to change (%d)", len(m.newDirs))) + "\n")
	if m.project != "" {
		sb.WriteString("project    " + m.projectStyle(m.project).Bold(true).Render("● "+m.project) +
			mutedSt.Render("   the session joins it once agyh sees it") + "\n")
	}
	sb.WriteString("\n" + m.newPrompt.View() + "\n\n")
	sb.WriteString(mutedSt.Render("enter start · esc cancel"))
	return sb.String()
}

func (m *Model) askProject() (tea.Model, tea.Cmd) {
	h := m.selected()
	if m.mode == modeDetail {
		h = m.current
	}
	if h == nil {
		return m, nil
	}
	m.current = h
	m.prompt.Prompt, m.prompt.Placeholder = "project: ", "name (created if new) · tab completes"
	m.prompt.SetValue("")
	m.prompt.Focus()
	m.mode = modeProject
	return m, textinput.Blink
}

func (m *Model) resume() (tea.Model, tea.Cmd) {
	h := m.selected()
	if m.mode == modeDetail && m.current != nil {
		h = m.current
	}
	if h == nil {
		return m, nil
	}
	s := h.Session
	m.result.Resume = &s
	return m, tea.Quit
}

func (m *Model) copyID() {
	h := m.selected()
	if m.mode == modeDetail && m.current != nil {
		h = m.current
	}
	if h == nil {
		return
	}
	_, _ = osc52.New(h.ID).WriteTo(os.Stderr)
	m.status = "✓ copied " + h.ID
}

func (m *Model) openDetail(h store.Hit) {
	hc := h
	m.current = &hc
	m.mode = modeDetail
	m.view.SetContent(m.renderDetail(h))
	m.view.GotoTop()
}

func (m *Model) renderDetail(h store.Hit) string {
	w := max(m.width-2, 20)
	var sb strings.Builder
	sb.WriteString(titleSt.Render(h.Title) + "\n")
	sb.WriteString(mutedSt.Render(fmt.Sprintf("%s · %s · %s · %d messages · %s",
		h.Agent, hook.ShortenHome(h.Workspace), h.UpdatedAt.Local().Format("2006-01-02 15:04"), h.Messages, h.ID)) + "\n")
	if len(h.Projects) > 0 {
		sb.WriteString(m.projectChips(h.Projects) + "\n")
	}
	sb.WriteString("\n")
	_, msgs, err := source.LoadSessionOrArchive(m.ctx, h.Session)
	if err != nil {
		sb.WriteString("could not read transcript: " + err.Error())
		return sb.String()
	}
	body := lipgloss.NewStyle().Width(w)
	for _, msg := range msgs {
		label := agentSt.Render("◆ " + h.Agent)
		if msg.Role == "user" {
			label = userSt.Render("› you")
		}
		text := msg.Text
		if r := []rune(text); len(r) > 4000 {
			text = string(r[:4000]) + "…"
		}
		sb.WriteString(label + mutedSt.Render("  "+msg.At.Local().Format("15:04")) + "\n")
		sb.WriteString(body.Render(text) + "\n\n")
	}
	return sb.String()
}

func (m *Model) View() string {
	if m.width == 0 {
		return ""
	}
	switch m.mode {
	case modeDetail:
		return m.view.View() + "\n" + mutedSt.Render(fmt.Sprintf(
			"↑/↓ scroll · enter resume · p save to project · y copy id · esc back   %3.f%%", m.view.ScrollPercent()*100))
	case modeProjects:
		return m.viewProjects()
	case modeNew:
		return m.viewNew()
	}
	var sb strings.Builder
	header := titleSt.Render("agyh")
	scope := "all agents"
	if m.agents[m.agent] != "" {
		scope = m.agents[m.agent]
	}
	switch {
	case m.project != "":
	case m.show == showAgents:
		scope += " · 🤖 only started by agents"
	case m.show == showAll:
		scope += " · yours + 🤖 agents"
	}
	if m.loading {
		scope += " · searching…"
	}
	line := header + mutedSt.Render(fmt.Sprintf("  %s · %d sessions", scope, len(m.hits)))
	if m.project != "" {
		line += "  " + m.projectStyle(m.project).Bold(true).Render("● "+m.project)
	}
	if m.here > 0 {
		line += mutedSt.Render(fmt.Sprintf(" · 📁 %d in %s", m.here, filepath.Base(m.folder)))
	}
	if m.hidden > 0 {
		line += mutedSt.Render(fmt.Sprintf(" · 🤖 %d from agents hidden", m.hidden))
	}
	sb.WriteString(line + "\n")
	if m.mode == modeProject {
		sb.WriteString(m.prompt.View() + "\n\n")
	} else {
		sb.WriteString(m.search.View() + "\n\n")
	}
	if m.err != nil {
		sb.WriteString("error: " + m.err.Error() + "\n")
	}
	if len(m.hits) == 0 && m.err == nil {
		sb.WriteString(mutedSt.Render("  nothing here yet — run `agyh index` or change the filter") + "\n")
	}
	for i := m.offset; i < len(m.hits) && i < m.offset+m.rows(); i++ {
		if m.divided() && i == m.here {
			sb.WriteString(mutedSt.Render("  ── other folders "+strings.Repeat("─", max(m.width-22, 0))) + "\n")
		}
		sb.WriteString(m.renderRow(i) + "\n")
	}
	keys := "type to search · ↑/↓ · enter open · ctrl+o resume · ctrl+n new · ctrl+g projects · ctrl+p save · ctrl+t agents"
	if len(m.agents) > 2 {
		keys += " · tab agent"
	}
	sb.WriteString("\n" + mutedSt.Render(keys+" · ctrl+y copy · esc quit"))
	if m.status != "" {
		sb.WriteString("  " + statusSt.Render(m.status))
	}
	sb.WriteString("\n" + m.remoteLine())
	return sb.String()
}

// remoteLine tells the user whether approvals reach their phone, and how to fix it.
func (m *Model) remoteLine() string {
	if m.remote == "" {
		return mutedSt.Render("📱 phone not connected · run ") + selSt.Render("agyh connect telegram") +
			mutedSt.Render(" or ") + selSt.Render("agyh connect whatsapp") + mutedSt.Render(", then ") + selSt.Render("agyh bridge")
	}
	return mutedSt.Render("📱 " + m.remote)
}

func (m *Model) renderRow(i int) string {
	h := m.hits[i]
	tag := agentTags[h.Agent].Render(fmt.Sprintf("%-6s", h.Agent))
	when := ago(h.UpdatedAt)
	ws := hook.ShortenHome(h.Workspace)
	titleW := max(m.width-len(when)-14, 10)
	title := model.Truncate(h.Label(), titleW)
	marker := "  "
	line1 := fmt.Sprintf("%s%s %s", marker, tag, title)
	if i == m.cursor {
		marker = titleSt.Render("▸ ")
		line1 = fmt.Sprintf("%s%s %s", marker, tag, selSt.Render(title))
	}
	pad := max(m.width-lipgloss.Width(line1)-len(when)-1, 1)
	line1 += strings.Repeat(" ", pad) + mutedSt.Render(when)
	chips := ""
	if len(h.Projects) > 0 {
		chips = " " + m.projectChips(h.Projects)
	}
	rest := ws
	if h.Snippet != "" {
		rest += " · " + h.Snippet
	} else if h.Preview != "" {
		rest += " · " + h.Preview
	}
	room := max(m.width-10-lipgloss.Width(chips), 10)
	return line1 + "\n" + "         " + mutedSt.Render(model.Truncate(rest, room)) + chips
}

// projectChips renders "#name" tags, each in its project's color.
func (m *Model) projectChips(projects []string) string {
	chips := make([]string, len(projects))
	for i, p := range projects {
		chips[i] = m.projectStyle(p).Render("#" + p)
	}
	return strings.Join(chips, " ")
}

func ago(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 60*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
	return t.Local().Format("2006-01-02")
}
