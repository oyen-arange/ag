// Package tui implements the interactive terminal UI with Bubble Tea.
package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/nusagent/nusagent/internal/agent"
	"github.com/nusagent/nusagent/internal/config"
	"github.com/nusagent/nusagent/internal/llm"
	"github.com/nusagent/nusagent/internal/storage"
)

// Action tells the caller why the TUI exited.
type Action int

const (
	ActionQuit  Action = iota // user quit
	ActionSetup               // user asked for the provider setup wizard
)

// Options configures the TUI.
type Options struct {
	Agent *agent.Agent
	Cfg   *config.Config
	Store *storage.Store
	Cwd   string
}

// Run starts the TUI and blocks until it exits.
func Run(o Options) (Action, error) {
	br := &bridge{}
	m := newModel(o, br)
	p := tea.NewProgram(m, tea.WithAltScreen())
	br.prog = p
	_, err := p.Run()
	if m.cancel != nil {
		m.cancel()
	}
	return m.action, err
}

// ---- types ----

type blockKind int

const (
	bUser blockKind = iota
	bAssistant
	bTool
	bInfo
	bError
	bRaw
)

type block struct {
	kind  blockKind
	title string // tool name
	text  string // message text, or tool argument summary
	out   string // tool output
	diff  string // approved diff (write/edit)
	done  bool
}

type (
	agentEventMsg   agent.Event
	runDoneMsg      struct{ err error }
	approvalReqMsg  struct {
		req   agent.ApprovalRequest
		reply chan agent.Decision
	}
)

// bridge lets agent goroutines push messages into the running program.
type bridge struct{ prog *tea.Program }

func (b *bridge) send(m tea.Msg) {
	if b.prog != nil {
		b.prog.Send(m)
	}
}

type pickItem struct{ label, value string }

type picker struct {
	kind   string // provider | model | session
	title  string
	items  []pickItem
	cursor int
}

func (p *picker) view(width int) string {
	const visible = 10
	n := len(p.items)
	rows := n
	if rows > visible {
		rows = visible
	}
	start := 0
	if p.cursor >= rows {
		start = p.cursor - rows + 1
	}
	lines := []string{styleBold.Render(p.title), ""}
	for i := start; i < start+rows && i < n; i++ {
		if i == p.cursor {
			lines = append(lines, styleSelected.Render("▸ "+p.items[i].label))
		} else {
			lines = append(lines, "  "+p.items[i].label)
		}
	}
	lines = append(lines, "", styleDim.Render("↑/↓ select · Enter confirm · Esc cancel"))
	return stylePicker.Width(max(width-2, 20)).Render(strings.Join(lines, "\n"))
}

type model struct {
	ag    *agent.Agent
	cfg   *config.Config
	store *storage.Store
	cwd   string
	br    *bridge

	vp viewport.Model
	ta textarea.Model
	sp spinner.Model

	blocks    []block
	streaming bool
	busy      bool
	cancel    context.CancelFunc

	approval *approvalState
	picker   *picker

	history []string
	histIdx int

	width, height int
	ready         bool
	action        Action
}

func newModel(o Options, br *bridge) *model {
	ta := textarea.New()
	ta.Placeholder = "Ask NUSagent…   (Enter: send · Alt+Enter: newline · /help)"
	ta.Prompt = "❯ "
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.SetHeight(3)
	ta.KeyMap.InsertNewline.SetKeys("alt+enter", "ctrl+j")
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(cAccent)

	m := &model{
		ag: o.Agent, cfg: o.Cfg, store: o.Store, cwd: o.Cwd, br: br,
		vp: viewport.New(80, 20), ta: ta, sp: sp,
	}

	m.ag.OnEvent = func(e agent.Event) { br.send(agentEventMsg(e)) }
	m.ag.Approve = func(ctx context.Context, req agent.ApprovalRequest) agent.Decision {
		reply := make(chan agent.Decision, 1)
		br.send(approvalReqMsg{req: req, reply: reply})
		select {
		case d := <-reply:
			return d
		case <-ctx.Done():
			return agent.Deny
		}
	}

	if len(m.ag.Messages) > 0 {
		m.blocks = historyBlocks(m.ag.Messages)
	} else {
		m.blocks = m.welcome()
	}
	return m
}

func (m *model) welcome() []block {
	text := "Welcome to NUSagent — an autonomous coding agent for your terminal.\n" +
		"Working in " + shortPath(m.cwd) + "\n\n" +
		"Describe a task in plain language, e.g. \"explain this project\" or \"add unit tests for main.go\".\n" +
		"Type /help to see all commands. Risky actions ask for your approval first."
	return []block{{kind: bInfo, text: text}}
}

// ---- bubbletea ----

func (m *model) Init() tea.Cmd { return textarea.Blink }

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height, m.ready = msg.Width, msg.Height, true
		m.layout()
		m.refresh()
		return m, nil

	case spinner.TickMsg:
		if !m.busy {
			return m, nil
		}
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		return m, cmd

	case agentEventMsg:
		m.handleEvent(agent.Event(msg))
		return m, nil

	case runDoneMsg:
		m.finishRun(msg.err)
		return m, nil

	case approvalReqMsg:
		m.approval = &approvalState{req: msg.req, reply: msg.reply}
		m.layout()
		m.refresh()
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	return m, cmd
}

func (m *model) View() string {
	if !m.ready {
		return "Starting NUSagent…"
	}
	header := lipgloss.NewStyle().MaxWidth(m.width).Render(
		styleHeader.Render("NUSagent") + styleDim.Render("  ·  "+shortPath(m.cwd)))
	bottom := m.overlay()
	if bottom == "" {
		bottom = styleInputBox.Width(m.width - 2).Render(m.ta.View())
	}
	return lipgloss.JoinVertical(lipgloss.Left, header, m.vp.View(), bottom, m.footer())
}

func (m *model) overlay() string {
	switch {
	case m.approval != nil:
		return m.approval.view(m.width, max(5, m.height-12))
	case m.picker != nil:
		return m.picker.view(m.width)
	}
	return ""
}

func (m *model) layout() {
	if m.width == 0 {
		return
	}
	wasBottom := m.vp.AtBottom()
	m.ta.SetWidth(max(m.width-4, 10))
	bottomH := 5 // input box: 3 text rows + border
	if ov := m.overlay(); ov != "" {
		bottomH = lipgloss.Height(ov)
	}
	m.vp.Width = m.width
	m.vp.Height = max(m.height-1-bottomH-1, 3)
	if wasBottom {
		m.vp.GotoBottom()
	}
}

func (m *model) refresh() {
	if !m.ready {
		return
	}
	atBottom := m.vp.AtBottom() || m.vp.TotalLineCount() == 0
	m.vp.SetContent(m.render())
	if atBottom {
		m.vp.GotoBottom()
	}
}

func (m *model) footer() string {
	t := m.ag.Snapshot()
	prov, mdl := "—", "—"
	if p := m.ag.Provider; p != nil {
		prov = shortProvider(p.Name())
		mdl = p.Model()
		if i := strings.LastIndex(mdl, "/"); i >= 0 {
			mdl = mdl[i+1:]
		}
	}
	left := styleHeader.Render(fmt.Sprintf("[%s | %s | %s tokens | $%.2f]",
		prov, mdl, storage.FormatTokens(int64(t.Total)), t.Cost))

	var right string
	switch {
	case m.busy:
		right = m.sp.View() + styleDim.Render(" working… Esc to interrupt")
	default:
		right = styleDim.Render("/help · Ctrl+C quit")
	}
	if m.ag.Yolo {
		right = styleYolo.Render("⚡YOLO ") + right
	}
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	return lipgloss.NewStyle().MaxWidth(m.width).Render(left + strings.Repeat(" ", gap) + right)
}

// ---- keys ----

func (m *model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.approval != nil {
		return m.handleApprovalKey(msg)
	}
	if m.picker != nil {
		return m.handlePickerKey(msg)
	}

	switch msg.String() {
	case "ctrl+c":
		if m.busy && m.cancel != nil {
			m.cancel()
			return m, nil
		}
		if strings.TrimSpace(m.ta.Value()) != "" {
			m.ta.Reset()
			return m, nil
		}
		m.action = ActionQuit
		return m, tea.Quit
	case "ctrl+d":
		if m.cancel != nil {
			m.cancel()
		}
		m.action = ActionQuit
		return m, tea.Quit
	case "esc":
		if m.busy && m.cancel != nil {
			m.cancel()
		}
		return m, nil
	case "pgup", "pgdown":
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		return m, cmd
	case "ctrl+p":
		m.historyMove(-1)
		return m, nil
	case "ctrl+n":
		m.historyMove(1)
		return m, nil
	case "enter":
		text := strings.TrimSpace(m.ta.Value())
		if text == "" {
			return m, nil
		}
		if m.busy {
			m.addBlock(block{kind: bInfo, text: "The agent is still working — wait for it or press Esc to interrupt."})
			return m, nil
		}
		m.ta.Reset()
		m.history = append(m.history, text)
		m.histIdx = len(m.history)
		if strings.HasPrefix(text, "/") {
			if cmd, handled := m.handleSlash(text); handled {
				return m, cmd
			}
		}
		return m, m.startRun(text)
	}

	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	return m, cmd
}

func (m *model) historyMove(delta int) {
	if len(m.history) == 0 {
		return
	}
	m.histIdx += delta
	if m.histIdx < 0 {
		m.histIdx = 0
	}
	if m.histIdx >= len(m.history) {
		m.histIdx = len(m.history)
		m.ta.Reset()
		return
	}
	m.ta.SetValue(m.history[m.histIdx])
}

func (m *model) handleApprovalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	var dec agent.Decision
	switch strings.ToLower(msg.String()) {
	case "y":
		dec = agent.AllowOnce
	case "a":
		dec = agent.AllowAlways
	case "n", "esc":
		dec = agent.Deny
	case "ctrl+c":
		dec = agent.Deny
		if m.cancel != nil {
			m.cancel()
		}
	default:
		return m, nil
	}
	if dec != agent.Deny && (m.approval.req.Tool == "write_file" || m.approval.req.Tool == "edit_file") {
		if i := m.lastToolIndex(); i >= 0 {
			m.blocks[i].diff = m.approval.req.Preview
		}
	}
	m.approval.reply <- dec
	m.approval = nil
	m.layout()
	m.refresh()
	return m, nil
}

func (m *model) handlePickerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.picker
	switch msg.String() {
	case "up", "k":
		if p.cursor > 0 {
			p.cursor--
		}
	case "down", "j":
		if p.cursor < len(p.items)-1 {
			p.cursor++
		}
	case "esc", "ctrl+c", "q":
		m.picker = nil
		m.layout()
		m.refresh()
	case "enter":
		item := p.items[p.cursor]
		kind := p.kind
		m.picker = nil
		m.layout()
		cmd := m.pickerSelect(kind, item)
		m.refresh()
		return m, cmd
	}
	return m, nil
}

// ---- running the agent ----

func (m *model) startAsync(fn func(ctx context.Context) error) tea.Cmd {
	m.busy = true
	m.streaming = false
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	return tea.Batch(m.sp.Tick, func() tea.Msg { return runDoneMsg{err: fn(ctx)} })
}

func (m *model) startRun(text string) tea.Cmd {
	m.addBlock(block{kind: bUser, text: text})
	ag := m.ag
	return m.startAsync(func(ctx context.Context) error { return ag.Run(ctx, text) })
}

func (m *model) finishRun(err error) {
	m.busy = false
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	m.streaming = false
	if m.approval != nil {
		m.approval = nil
		m.layout()
	}
	for i := range m.blocks {
		if m.blocks[i].kind == bTool {
			m.blocks[i].done = true
		}
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			m.blocks = append(m.blocks, block{kind: bInfo, text: "Interrupted."})
		} else {
			m.blocks = append(m.blocks, block{kind: bError, text: err.Error()})
		}
	}
	m.refresh()
}

func (m *model) handleEvent(e agent.Event) {
	switch e.Kind {
	case agent.EvText:
		if !m.streaming {
			m.blocks = append(m.blocks, block{kind: bAssistant})
			m.streaming = true
		}
		m.blocks[len(m.blocks)-1].text += e.Text
	case agent.EvToolStart:
		m.streaming = false
		m.blocks = append(m.blocks, block{kind: bTool, title: e.Tool, text: e.Text})
	case agent.EvToolOutput:
		if i := m.lastToolIndex(); i >= 0 && !m.blocks[i].done {
			out := m.blocks[i].out + cleanOutput(e.Text)
			if len(out) > 20000 {
				out = out[len(out)-20000:]
			}
			m.blocks[i].out = out
		}
	case agent.EvToolResult:
		if i := m.lastToolIndex(); i >= 0 {
			m.blocks[i].out = cleanOutput(e.Text)
			m.blocks[i].done = true
		}
	case agent.EvInfo:
		m.streaming = false
		m.blocks = append(m.blocks, block{kind: bInfo, text: e.Text})
	case agent.EvError:
		m.streaming = false
		m.blocks = append(m.blocks, block{kind: bError, text: e.Text})
	case agent.EvUsage, agent.EvDone:
		// footer is computed on every View
	}
	m.refresh()
}

func (m *model) lastToolIndex() int {
	for i := len(m.blocks) - 1; i >= 0; i-- {
		if m.blocks[i].kind == bTool {
			return i
		}
	}
	return -1
}

func (m *model) addBlock(b block) {
	m.streaming = false
	m.blocks = append(m.blocks, b)
	m.refresh()
}

// ---- slash commands ----

const helpText = `Commands
  /help       Show this help
  /provider   Switch provider profile, or add one with the setup wizard
  /model      Pick a model for the current provider (or: /model <id>)
  /usage      Token & cost statistics (today, this month, per provider)
  /clear      Start a new, empty session
  /compact    Summarize the conversation to free up context
  /init       Analyze the project and generate NUSAGENT.md
  /sessions   Browse and resume previous sessions
  /exit       Quit

Keys
  Enter send · Alt+Enter newline · Ctrl+P/Ctrl+N input history
  Esc interrupt the agent · PgUp/PgDn scroll · Ctrl+C quit

Approvals
  Y allow once · N deny · A always allow that tool for this session`

var knownCommands = map[string]bool{
	"/help": true, "/provider": true, "/model": true, "/usage": true, "/clear": true,
	"/compact": true, "/init": true, "/sessions": true, "/exit": true, "/quit": true,
}

// handleSlash returns (cmd, handled). handled=false means "treat as a normal
// prompt" (e.g. the user typed a file path starting with "/").
func (m *model) handleSlash(text string) (tea.Cmd, bool) {
	parts := strings.Fields(text)
	cmd := strings.ToLower(parts[0])
	args := parts[1:]

	if !knownCommands[cmd] {
		if strings.Contains(cmd[1:], "/") {
			return nil, false
		}
		m.addBlock(block{kind: bInfo, text: fmt.Sprintf("Unknown command %s — type /help.", cmd)})
		return nil, true
	}

	mutating := map[string]bool{"/provider": true, "/model": true, "/clear": true, "/compact": true, "/init": true, "/sessions": true}
	if m.busy && mutating[cmd] {
		m.addBlock(block{kind: bInfo, text: "The agent is busy — press Esc to interrupt first."})
		return nil, true
	}

	switch cmd {
	case "/help":
		m.addBlock(block{kind: bRaw, text: helpText})
	case "/exit", "/quit":
		m.action = ActionQuit
		return tea.Quit, true
	case "/clear":
		if err := m.ag.NewSession(); err != nil {
			m.addBlock(block{kind: bError, text: err.Error()})
			break
		}
		m.blocks = m.welcome()
		m.refresh()
	case "/usage":
		report, err := m.store.UsageReport()
		if err != nil {
			m.addBlock(block{kind: bError, text: err.Error()})
			break
		}
		m.addBlock(block{kind: bRaw, text: strings.TrimRight(report, "\n")})
	case "/provider":
		m.openProviderPicker()
	case "/model":
		if len(args) > 0 {
			m.setModel(args[0])
		} else {
			m.openModelPicker()
		}
	case "/sessions":
		m.openSessionPicker()
	case "/compact":
		m.addBlock(block{kind: bInfo, text: "Compacting the conversation…"})
		ag := m.ag
		return m.startAsync(func(ctx context.Context) error { return ag.Compact(ctx, true) }), true
	case "/init":
		m.addBlock(block{kind: bUser, text: "/init — analyzing the project to generate NUSAGENT.md"})
		ag := m.ag
		return m.startAsync(func(ctx context.Context) error {
			err := ag.Run(ctx, agent.InitPrompt)
			ag.RefreshSystem()
			return err
		}), true
	}
	return nil, true
}

func (m *model) openPicker(p *picker) {
	m.picker = p
	m.layout()
	m.refresh()
}

func (m *model) openProviderPicker() {
	active := m.cfg.Active()
	var items []pickItem
	cursor := 0
	for i, p := range m.cfg.Profiles {
		mark := "  "
		if active != nil && p.Name == active.Name {
			mark = "✓ "
			cursor = i
		}
		items = append(items, pickItem{
			label: fmt.Sprintf("%s%s — %s · %s", mark, p.Name, p.Model, p.BaseURL),
			value: p.Name,
		})
	}
	items = append(items, pickItem{label: "＋ Add / reconfigure a provider (setup wizard)", value: "__wizard__"})
	m.openPicker(&picker{kind: "provider", title: "Switch provider", items: items, cursor: cursor})
}

func (m *model) openModelPicker() {
	p := m.cfg.Active()
	if p == nil {
		m.addBlock(block{kind: bError, text: "No provider configured. Use /provider."})
		return
	}
	var models []string
	if pr, ok := config.FindPreset(p.Kind); ok {
		models = append(models, pr.Models...)
		if pr.FetchModels {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if found, err := llm.ListOllamaModels(ctx, p.BaseURL); err == nil && len(found) > 0 {
				models = found
			}
			cancel()
		}
	}
	ordered := []string{p.Model}
	for _, mm := range models {
		if mm != p.Model {
			ordered = append(ordered, mm)
		}
	}
	items := make([]pickItem, 0, len(ordered))
	for i, mm := range ordered {
		label := "  " + mm
		if i == 0 {
			label = "✓ " + mm
		}
		items = append(items, pickItem{label: label, value: mm})
	}
	m.openPicker(&picker{kind: "model", title: "Choose a model (or type /model <id> for any other)", items: items})
}

func (m *model) openSessionPicker() {
	sessions, err := m.store.ListSessions(25)
	if err != nil {
		m.addBlock(block{kind: bError, text: err.Error()})
		return
	}
	if len(sessions) == 0 {
		m.addBlock(block{kind: bInfo, text: "No saved sessions yet."})
		return
	}
	items := make([]pickItem, 0, len(sessions))
	for _, s := range sessions {
		title := s.Title
		if title == "" {
			title = "(untitled)"
		}
		marker := "  "
		if s.ID == m.ag.SessionID {
			marker = "✓ "
		}
		items = append(items, pickItem{
			label: fmt.Sprintf("%s#%d  %s  ·  %s · %d msgs · %s", marker, s.ID, title, filepath.Base(s.Cwd), s.Messages, timeAgo(s.UpdatedAt)),
			value: fmt.Sprint(s.ID),
		})
	}
	m.openPicker(&picker{kind: "session", title: "Resume a session", items: items})
}

func (m *model) pickerSelect(kind string, it pickItem) tea.Cmd {
	switch kind {
	case "provider":
		if it.value == "__wizard__" {
			m.action = ActionSetup
			return tea.Quit
		}
		p := m.cfg.Get(it.value)
		if p == nil {
			return nil
		}
		m.cfg.ActiveName = p.Name
		_ = m.cfg.Save()
		m.ag.UseProfile(*p)
		m.addBlock(block{kind: bInfo, text: fmt.Sprintf("Switched to %s (%s).", p.Name, p.Model)})
	case "model":
		m.setModel(it.value)
	case "session":
		var id int64
		fmt.Sscan(it.value, &id)
		if err := m.ag.LoadSession(id); err != nil {
			m.addBlock(block{kind: bError, text: err.Error()})
			return nil
		}
		m.blocks = historyBlocks(m.ag.Messages)
		m.addBlock(block{kind: bInfo, text: fmt.Sprintf("Resumed session #%d (%d messages).", id, len(m.ag.Messages))})
	}
	return nil
}

func (m *model) setModel(id string) {
	p := m.cfg.Active()
	if p == nil {
		m.addBlock(block{kind: bError, text: "No provider configured. Use /provider."})
		return
	}
	p.Model = id
	_ = m.cfg.Save()
	m.ag.SetModel(id, p.ContextWindow)
	m.addBlock(block{kind: bInfo, text: fmt.Sprintf("Model set to %s on %s.", id, p.Name)})
}

// ---- rendering ----

func (m *model) render() string {
	w := max(m.width-2, 20)
	parts := make([]string, 0, len(m.blocks))
	for _, b := range m.blocks {
		parts = append(parts, m.renderBlock(b, w))
	}
	return strings.Join(parts, "\n\n")
}

func wrap(w int, s string) string { return lipgloss.NewStyle().Width(w).Render(s) }

func (m *model) renderBlock(b block, w int) string {
	switch b.kind {
	case bUser:
		return wrap(w, styleUserMark.Render("❯ ")+b.text)
	case bAssistant:
		return wrap(w, styleAsstMark.Render("● ")+b.text)
	case bInfo:
		return wrap(w, styleInfo.Render(b.text))
	case bError:
		return wrap(w, styleError.Render("✗ "+b.text))
	case bRaw:
		return b.text
	case bTool:
		return m.renderTool(b, w)
	}
	return ""
}

func (m *model) renderTool(b block, w int) string {
	head := styleTool.Render("⚙ "+b.title) + "  " + styleDim.Render(oneLine(b.text, 160))
	lines := []string{wrap(w, head)}
	if b.diff != "" {
		lines = append(lines, indent(colorizeDiff(b.diff, 40), "  "))
	}
	if out := toolOutputView(b); out != "" {
		style := styleDim
		if strings.HasPrefix(b.out, "Error:") || strings.HasPrefix(b.out, "Blocked:") || strings.HasPrefix(b.out, "The user denied") {
			style = styleError
		}
		lines = append(lines, style.Render(indent(wrap(max(w-4, 10), out), "  │ ")))
	}
	return strings.Join(lines, "\n")
}

func toolOutputView(b block) string {
	out := strings.TrimRight(b.out, "\n")
	if out == "" {
		return ""
	}
	switch {
	case !b.done:
		return tailLines(out, 6)
	case strings.HasPrefix(out, "Error:") || strings.HasPrefix(out, "Blocked:") || strings.HasPrefix(out, "The user denied"):
		return headLines(out, 6)
	case b.title == "read_file" || b.title == "view_file":
		return fmt.Sprintf("%d lines", strings.Count(out, "\n")+1)
	case b.title == "bash":
		return tailLines(out, 12)
	case b.title == "write_file" || b.title == "edit_file":
		return headLines(out, 3)
	}
	return headLines(out, 10)
}

func headLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n… (+%d more lines)", len(lines)-n)
}

func tailLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return fmt.Sprintf("… (%d earlier lines)\n", len(lines)-n) + strings.Join(lines[len(lines)-n:], "\n")
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// cleanOutput removes ANSI escapes and turns carriage-return progress output
// into plain lines so it cannot corrupt the layout.
func cleanOutput(s string) string {
	s = ansiRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

func shortPath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

func shortProvider(kind string) string {
	names := map[string]string{
		"openai": "OpenAI", "anthropic": "Anthropic", "gemini": "Gemini", "openrouter": "OpenRouter",
		"deepseek": "DeepSeek", "groq": "Groq", "ollama": "Ollama", "custom": "Custom",
	}
	if n, ok := names[kind]; ok {
		return n
	}
	return kind
}

func timeAgo(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// historyBlocks rebuilds the transcript of a resumed session.
func historyBlocks(msgs []llm.Message) []block {
	var bs []block
	idx := map[string]int{}
	for _, msg := range msgs {
		switch msg.Role {
		case "user":
			if strings.HasPrefix(msg.Content, "[Summary of the earlier conversation") {
				bs = append(bs, block{kind: bInfo, text: "(earlier conversation was compacted into a summary)"})
				continue
			}
			bs = append(bs, block{kind: bUser, text: msg.Content})
		case "assistant":
			if strings.TrimSpace(msg.Content) != "" {
				bs = append(bs, block{kind: bAssistant, text: msg.Content})
			}
			for _, tc := range msg.ToolCalls {
				bs = append(bs, block{kind: bTool, title: tc.Function.Name, text: oneLine(tc.Function.Arguments, 100), done: true})
				idx[tc.ID] = len(bs) - 1
			}
		case "tool":
			if i, ok := idx[msg.ToolCallID]; ok {
				bs[i].out = msg.Content
			}
		}
	}
	return bs
}
