package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

type screen int

const (
	screenJobs  screen = iota
	screenTasks        // tasks of one array
	screenLog
	screenText // output of why or io
)

type (
	snapMsg    struct{ s *snapshot }
	refreshMsg struct{ gen int }
	logTickMsg struct{ seq int }
	logMsg     struct {
		seq   int
		path  string
		lines []string
		err   error
	}
	textMsg struct {
		seq  int
		text string
	}
	cancelMsg struct {
		id  string
		err error
	}
)

type tui struct {
	every         time.Duration
	width, height int
	snap          *snapshot
	loading       bool // a snapshot is being taken
	again         bool // take another one straight after
	gen           int  // invalidates refresh timers of earlier rounds
	paused        bool

	screen screen
	back   screen // where log and text screens return to
	array  string // array shown on the task screen
	sel    [2]string
	pos    [2]int // last row of the selection, used when the job is gone
	top    [2]int // first visible row

	seq     int // drops answers for a screen that was left
	title   string
	logPath string
	lines   []string
	scroll  int // lines above the end

	confirm string // job to cancel after y
	notice  string
}

func cmdWatch(sec int) error {
	initColors(true)
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("slurm w needs a terminal; use plain slurm in scripts")
	}
	_, err := tea.NewProgram(&tui{every: time.Duration(sec) * time.Second, width: 100, height: 24}).Run()
	return err
}

func (m *tui) Init() tea.Cmd { return m.refresh(false) }

func (m *tui) refresh(force bool) tea.Cmd {
	if m.loading {
		m.again = m.again || force
		return nil
	}
	m.loading = true
	prev, focus := m.snap, m.array
	return func() tea.Msg { return snapMsg{takeSnapshot(prev, focus, force)} }
}

func (m *tui) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case snapMsg:
		m.snap, m.loading = msg.s, false
		m.gen++
		if m.again {
			m.again = false
			return m, m.refresh(true)
		}
		gen := m.gen
		return m, tea.Tick(m.every, func(time.Time) tea.Msg { return refreshMsg{gen} })
	case refreshMsg:
		if msg.gen == m.gen && !m.paused {
			return m, m.refresh(false)
		}
	case logMsg:
		if msg.seq != m.seq {
			break
		}
		if msg.err != nil {
			m.lines = []string{msg.err.Error()}
			if m.logPath == "" {
				break
			}
			msg.path, msg.lines = m.logPath, m.lines // try again in a second
		}
		if m.scroll > 0 && len(msg.lines) > len(m.lines) {
			m.scroll += len(msg.lines) - len(m.lines) // keep the text in place while the log grows
		}
		m.logPath, m.lines = msg.path, msg.lines
		m.title = filepath.Base(msg.path)
		seq := m.seq
		return m, tea.Tick(time.Second, func(time.Time) tea.Msg { return logTickMsg{seq} })
	case logTickMsg:
		if msg.seq == m.seq {
			return m, readLog(m.seq, m.logPath)
		}
	case textMsg:
		if msg.seq == m.seq {
			m.lines = strings.Split(strings.TrimRight(msg.text, "\n"), "\n")
		}
	case cancelMsg:
		m.notice = green("cancelled " + msg.id)
		if msg.err != nil {
			m.notice = red(msg.err.Error())
		}
		return m, m.refresh(true)
	case tea.KeyPressMsg:
		return m, m.key(msg.String())
	}
	return m, nil
}

func (m *tui) key(k string) tea.Cmd {
	if k == "ctrl+c" {
		return tea.Quit
	}
	if m.confirm != "" {
		id := m.confirm
		m.confirm = ""
		if k != "y" && k != "Y" {
			m.notice = "not cancelled"
			return nil
		}
		return func() tea.Msg {
			target := id
			if spec, _, limited := strings.Cut(id, "%"); limited {
				target = spec + "]" // scancel rejects the limit in 100_[3-30%2]
			}
			_, err := query(15*time.Second, "scancel", target)
			return cancelMsg{id, err}
		}
	}
	m.notice = ""
	switch k {
	case "p":
		m.paused = !m.paused
		if !m.paused {
			return m.refresh(false)
		}
		return nil
	case "r":
		return m.refresh(true)
	}
	if m.screen == screenLog || m.screen == screenText {
		return m.keyText(k)
	}
	return m.keyList(k)
}

func (m *tui) keyText(k string) tea.Cmd {
	page := max(1, m.bodyHeight()-1)
	switch k {
	case "q", "esc", "left", "h", "backspace":
		m.screen = m.back
		m.seq++
		return nil
	case "up", "k":
		m.scroll++
	case "down", "j":
		m.scroll--
	case "pgup", "b", "ctrl+u":
		m.scroll += page
	case "pgdown", "space", "ctrl+d":
		m.scroll -= page
	case "g", "home":
		m.scroll = len(m.lines)
	case "G", "end":
		m.scroll = 0
	}
	m.scroll = min(max(0, m.scroll), max(0, len(m.lines)-m.bodyHeight()))
	return nil
}

func (m *tui) keyList(k string) tea.Cmd {
	list := m.screen
	rows := m.rows()
	at := m.locate(rows)
	move := func(step, count int) {
		for i := at + step; i >= 0 && i < len(rows) && count > 0; i += step {
			if rows[i].id != "" {
				at = i
				count--
			}
		}
		if at >= 0 {
			m.sel[list], m.pos[list] = rows[at].id, at
		}
	}
	switch k {
	case "q", "esc", "left", "h", "backspace":
		if list == screenTasks {
			m.screen, m.array = screenJobs, ""
			return nil
		}
		if k == "q" {
			return tea.Quit
		}
		return nil
	case "up", "k":
		move(-1, 1)
		return nil
	case "down", "j":
		move(1, 1)
		return nil
	case "pgup", "ctrl+u":
		move(-1, m.bodyHeight())
		return nil
	case "pgdown", "ctrl+d":
		move(1, m.bodyHeight())
		return nil
	case "g", "home":
		move(-1, len(rows))
		return nil
	case "G", "end":
		move(1, len(rows))
		return nil
	}
	if at < 0 {
		return nil
	}
	id := rows[at].id
	switch k {
	case "enter", "right":
		if list == screenJobs && rows[at].array {
			m.screen, m.array = screenTasks, id
			m.sel[screenTasks], m.pos[screenTasks], m.top[screenTasks] = "", 0, 0
			m.again = m.loading // the running one does not know this array yet
			return m.refresh(false)
		}
		return m.openLog(id)
	case "l":
		return m.openLog(id)
	case "i":
		return m.openText(id, "io", ioOutput)
	case "y":
		return m.openText(id, "why", whyOutput)
	case "x":
		if !m.queued(id) {
			m.notice = id + " is not in the queue"
			return nil
		}
		m.confirm = id
	}
	return nil
}

func (m *tui) open(s screen, title string) int {
	m.back, m.screen = m.screen, s
	m.seq++
	m.title, m.lines, m.scroll, m.logPath = title, []string{dim("loading...")}, 0, ""
	return m.seq
}

func (m *tui) openLog(id string) tea.Cmd {
	seq := m.open(screenLog, "log of "+id)
	return func() tea.Msg {
		path, err := cmdLogPath(id)
		if err != nil {
			return logMsg{seq: seq, err: err}
		}
		return readLog(seq, path)()
	}
}

func (m *tui) openText(id, name string, f func(string) (string, error)) tea.Cmd {
	seq := m.open(screenText, name+" "+id)
	return func() tea.Msg {
		out, err := f(id)
		if err != nil {
			out = red(err.Error())
		}
		return textMsg{seq, out}
	}
}

// queued tells whether a job or a single task can still be cancelled.
func (m *tui) queued(id string) bool {
	if m.snap == nil {
		return false
	}
	key, sub, isTask := strings.Cut(id, "_")
	for _, g := range m.snap.groups {
		if g.Key != key {
			continue
		}
		if !isTask || strings.HasPrefix(sub, "[") {
			return true
		}
		for _, t := range g.Tasks {
			if t.ID == id {
				return true
			}
		}
	}
	return false
}

func (m *tui) rows() []row {
	switch {
	case m.snap == nil:
		return []row{{text: dim("asking Slurm...")}}
	case m.screen == screenTasks:
		return taskRows(m.snap, m.array)
	}
	rows := bodyRows(m.snap, 0)
	if len(rows) == 0 {
		return []row{{text: "no jobs in the queue and no failures in the last 24 hours"}}
	}
	return rows
}

// taskRows lists the tasks of one array: failures, then running, then the rest.
func taskRows(s *snapshot, key string) []row {
	var g *jobGroup
	live := map[string]task{}
	for _, other := range s.groups {
		if other.Key == key {
			g = other
			for _, t := range g.Tasks {
				live[t.ID] = t
			}
		}
	}
	type item struct {
		rank int
		num  int
		row  row
	}
	var items []item
	add := func(rank int, id, state, elapsed, rest string) {
		_, sub, _ := strings.Cut(id, "_")
		num := 0
		fmt.Sscanf(strings.TrimPrefix(sub, "["), "%d", &num)
		items = append(items, item{rank, num, row{id: id, text: fmt.Sprintf("%-16s %s %10s  %s", trunc(id, 16), state, elapsed, rest)}})
	}
	for id, t := range live {
		u, ok := s.usage[t.Raw]
		add(1, id, green(fmt.Sprintf("%-13s", "RUNNING")), t.Elapsed,
			memField(u.RSS, g.Mem, 11)+" "+cpuField(u, ok, g.Cpus)+" left "+t.Left+"  "+t.Node)
	}
	for _, e := range s.arrays[key] {
		if _, ok := live[e.ID]; ok {
			continue
		}
		state := fmt.Sprintf("%-13s", e.State)
		switch {
		case isFailState(e.State):
			add(0, e.ID, red(state), e.Elapsed, "exit "+e.ExitCode+"  "+endTime(e.End))
		case e.State == "PENDING":
			add(2, e.ID, yellow(state), "-", "")
		default:
			add(3, e.ID, dim(state), e.Elapsed, endTime(e.End))
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].rank != items[j].rank {
			return items[i].rank < items[j].rank
		}
		return items[i].num < items[j].num
	})
	rows := []row{{text: dim(fmt.Sprintf("%-16s %-13s %10s", "TASK", "STATE", "ELAPSED"))}}
	if len(items) == 0 {
		return append(rows, row{text: dim("loading...")})
	}
	for _, it := range items {
		rows = append(rows, it.row)
	}
	return rows
}

// locate returns the row of the selection. A job that is gone hands the
// selection to the row that took its place.
func (m *tui) locate(rows []row) int {
	if m.screen > screenTasks {
		return -1
	}
	near := -1
	for i, r := range rows {
		if r.id == "" {
			continue
		}
		if r.id == m.sel[m.screen] {
			m.pos[m.screen] = i
			return i
		}
		if near < 0 || i <= m.pos[m.screen] {
			near = i
		}
	}
	return near
}

func (m *tui) header() []string {
	var lines []string
	if m.snap == nil {
		lines = []string{dim("SLURM")}
	} else {
		lines = headerLines(m.snap)
	}
	if m.paused {
		lines[0] += "  ·  " + yellow("PAUSED")
	}
	switch m.screen {
	case screenTasks:
		lines = append(lines, "", yellow("array "+m.array))
	case screenLog, screenText:
		lines = append(lines[:1], yellow(m.title))
	}
	return append(lines, "")
}

func (m *tui) footer() string {
	switch {
	case m.confirm != "":
		what := m.confirm
		if m.snap != nil {
			for _, g := range m.snap.groups {
				if g.Key == m.confirm && g.isArray() {
					what += fmt.Sprintf(" (all %d running and %d waiting tasks)", g.Run, g.Pend)
				}
			}
		}
		return red("cancel "+what+"?") + "  y yes  any other key no"
	case m.notice != "":
		return m.notice
	case m.screen == screenLog:
		return dim("esc back  up/down scroll  g top  G follow")
	case m.screen == screenText:
		return dim("esc back  up/down scroll")
	case m.screen == screenTasks:
		return dim("esc back  enter log  y why  i io  x cancel  r refresh  p pause")
	}
	return dim("enter open  l log  y why  i io  x cancel  r refresh  p pause  q quit")
}

func (m *tui) bodyHeight() int { return max(1, m.height-len(m.header())-2) }

func (m *tui) View() tea.View {
	header, height := m.header(), m.bodyHeight()
	lines := append([]string{}, header...)
	if m.screen <= screenTasks {
		rows := m.rows()
		at := m.locate(rows)
		top := &m.top[m.screen]
		if at >= 0 {
			// Show the headings above the first job as well.
			from := at
			for from > 0 && rows[from-1].id == "" {
				from--
			}
			if at-from < height && from < *top {
				*top = from
			} else if at < *top {
				*top = at
			}
			*top = max(*top, at-height+1)
		}
		*top = max(0, min(*top, len(rows)-height))
		for i := *top; i < len(rows) && i < *top+height; i++ {
			mark := "  "
			if i == at {
				mark = yellow("> ")
			}
			lines = append(lines, mark+rows[i].text)
		}
	} else {
		end := len(m.lines) - m.scroll
		lines = append(lines, m.lines[max(0, end-height):max(0, end)]...)
	}
	for len(lines) < m.height-1 {
		lines = append(lines, "")
	}
	lines = append(lines[:max(0, min(len(lines), m.height-1))], m.footer())
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], m.width, "")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	return v
}

const logTailBytes = 256 << 10

func readLog(seq int, path string) tea.Cmd {
	return func() tea.Msg {
		lines, err := tailLines(path)
		return logMsg{seq, path, lines, err}
	}
}

// tailLines returns the last lines of a log, at most logTailBytes of it.
func tailLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	start := max(0, info.Size()-logTailBytes)
	data, err := io.ReadAll(io.NewSectionReader(f, start, logTailBytes))
	if err != nil {
		return nil, err
	}
	text := string(data)
	if start > 0 {
		_, text, _ = strings.Cut(text, "\n") // the first line is cut off
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i := range lines {
		lines[i] = plainLine(lines[i])
	}
	return lines, nil
}

var escapeRe = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)?|[@-Z\\-_])`)

// plainLine shows a log line as a terminal would leave it: only the last
// state of a progress bar, and no control codes that could move the cursor.
func plainLine(s string) string {
	s = strings.TrimRight(s, "\r")
	s = s[strings.LastIndexByte(s, '\r')+1:]
	s = strings.ReplaceAll(escapeRe.ReplaceAllString(s, ""), "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, s)
}
