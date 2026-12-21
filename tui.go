package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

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
	reasonsMsg struct{ found, subjects map[string]string }
	planMsg    struct {
		plan *rerunPlan
		err  error
	}
	rerunMsg struct {
		id  string
		err error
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
	sel    [2]row
	pos    [2]int // last row of the selection, used when the job is gone
	top    [2]int // first visible row

	seq     int // drops answers for a screen that was left
	title   string
	logPath string
	lines   []string
	scroll  int // lines above the end

	folded     map[string]bool
	filter     string
	typing     bool              // the filter is being typed
	reasons    map[string]string // errors from logs; ended jobs never change
	subjects   map[string]string // by task ID
	slowest    bool
	readingLog bool
	triedAt    time.Time // snapshot whose running tasks were searched

	confirm string     // job to cancel after y
	plan    *rerunPlan // job to rerun after y
	notice  string
}

func cmdWatch(sec int) error {
	initColors(true)
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("slurm w needs a terminal; use plain slurm in scripts")
	}
	_, err := tea.NewProgram(&tui{every: time.Duration(sec) * time.Second, width: 100, height: 24, folded: map[string]bool{}, reasons: map[string]string{}, subjects: map[string]string{}}).Run()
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
	return func() tea.Msg { return snapMsg{takeSnapshot(prev, focus, force, true)} }
}

func (m *tui) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case snapMsg:
		ended := endedNotice(m.snap, msg.s)
		m.snap, m.loading = msg.s, false
		m.gen++
		cmds := []tea.Cmd{m.readReasons()}
		if ended != "" {
			m.notice = ended
			cmds = append(cmds, tea.Raw("\a"))
		}
		if m.again {
			m.again = false
			return m, tea.Batch(append(cmds, m.refresh(true))...)
		}
		gen := m.gen
		return m, tea.Batch(append(cmds, tea.Tick(m.every, func(time.Time) tea.Msg { return refreshMsg{gen} }))...)
	case reasonsMsg:
		m.readingLog = false
		for id, text := range msg.found {
			m.reasons[id] = text
		}
		for id, name := range msg.subjects {
			m.subjects[id] = name
		}
		return m, m.readReasons()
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
	case planMsg:
		m.plan = msg.plan
		if msg.err != nil {
			m.notice = yellow(msg.err.Error())
		}
	case rerunMsg:
		m.notice = green("submitted " + msg.id)
		if msg.err != nil {
			m.notice = red(msg.err.Error())
		}
		return m, m.refresh(true)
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
	if p := m.plan; p != nil {
		m.plan = nil
		if k != "y" && k != "Y" {
			m.notice = "nothing submitted"
			return nil
		}
		m.notice = "submitting..."
		return func() tea.Msg {
			id, err := p.run()
			return rerunMsg{id, err}
		}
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
	if m.typing {
		m.keyFilter(k)
		return nil
	}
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
			// Titles are a stop only when their jobs are hidden.
			section, title := strings.CutPrefix(rows[i].key, "#")
			if rows[i].id != "" || title && m.folded[section] {
				at = i
				count--
			}
		}
		if at >= 0 {
			m.sel[list], m.pos[list] = rows[at], at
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
		m.filter = ""
		return nil
	case "/":
		m.typing = list == screenJobs
		return nil
	case "tab", "shift+tab":
		if next := nextSection(rows, at, k == "tab"); next >= 0 {
			m.sel[list], m.pos[list] = rows[next], next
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
	if list == screenJobs && (k == "space" || k == "enter" && rows[at].id == "") {
		m.fold(rows, at)
		return nil
	}
	if list == screenTasks && k == "s" {
		m.slowest = !m.slowest
		m.sel[list], m.pos[list], m.top[list] = row{}, 0, 0
		return nil
	}
	id := rows[at].id
	if id == "" {
		return nil
	}
	switch k {
	case "enter", "right":
		if list == screenJobs && rows[at].array {
			m.screen, m.array = screenTasks, id
			m.sel[screenTasks], m.pos[screenTasks], m.top[screenTasks] = row{}, 0, 0
			m.again = m.loading // the running one does not know this array yet
			return tea.Batch(m.refresh(false), m.readReasons())
		}
		return m.openLog(id)
	case "l":
		return m.openLog(id)
	case "i":
		return m.openText(id, "io", ioOutput)
	case "y":
		return m.openText(id, "why", whyOutput)
	case "R":
		m.notice = "looking up " + id + "..."
		return func() tea.Msg {
			p, err := planRerun(id)
			return planMsg{p, err}
		}
	case "x":
		if !m.queued(id) {
			m.notice = id + " is not in the queue"
			return nil
		}
		m.confirm = id
	}
	return nil
}

func (m *tui) keyFilter(k string) {
	switch k {
	case "enter":
		m.typing = false
	case "esc":
		m.typing, m.filter = false, ""
	case "backspace":
		if r := []rune(m.filter); len(r) > 0 {
			m.filter = string(r[:len(r)-1])
		}
	case "space":
		m.filter += " "
	default:
		if utf8.RuneCountInString(k) == 1 {
			m.filter += k
		}
	}
}

// fold opens or closes the section that row at belongs to.
func (m *tui) fold(rows []row, at int) {
	for at > 0 && !strings.HasPrefix(rows[at].key, "#") {
		at--
	}
	section, ok := strings.CutPrefix(rows[at].key, "#")
	if ok {
		m.folded[section] = !m.folded[section]
		m.sel[screenJobs], m.pos[screenJobs] = rows[at], at
	}
}

// nextSection returns the first job of the next or previous section, or its
// title when it is folded. It wraps around.
func nextSection(rows []row, at int, forward bool) int {
	var titles []int
	current := 0
	for i, r := range rows {
		if strings.HasPrefix(r.key, "#") {
			if i <= at {
				current = len(titles)
			}
			titles = append(titles, i)
		}
	}
	if len(titles) == 0 {
		return -1
	}
	step := 1
	if !forward {
		step = len(titles) - 1
	}
	title := titles[(current+step)%len(titles)]
	for i := title + 1; i < len(rows) && !strings.HasPrefix(rows[i].key, "#"); i++ {
		if rows[i].id != "" {
			return i
		}
	}
	return title
}

// readReasons looks up the errors of failures on screen that are not known yet.
func (m *tui) readReasons() tea.Cmd {
	if m.readingLog || m.snap == nil {
		return nil
	}
	var todo []acctEntry
	want := func(e acctEntry) {
		if _, known := m.reasons[e.ID]; !known && needsLog(e) && len(todo) < 20 {
			todo = append(todo, e)
		}
	}
	for _, j := range endedJobs(m.snap.acct, func(e acctEntry) bool { return isFailState(e.State) }) {
		want(j.last)
	}
	for _, e := range m.snap.arrays[m.array] {
		want(e)
	}
	// A running task may not have named its subject yet, so ask again, but
	// only as often as history is loaded.
	var unnamed []acctEntry
	retry := m.triedAt != m.snap.slowAt
	if m.array != "" {
		items, _ := arrayTasks(m.snap, m.array)
		for _, it := range items {
			name, known := m.subjects[it.ID]
			if it.State != "PENDING" && (!known || name == "" && it.State == "RUNNING" && retry) {
				unnamed = append(unnamed, it.acctEntry)
			}
		}
		m.triedAt = m.snap.slowAt
	}
	if len(todo)+len(unnamed) == 0 {
		return nil
	}
	m.readingLog = true
	history := append(append([]acctEntry{}, m.snap.arrays[m.array]...), m.snap.acct...)
	return func() tea.Msg { return reasonsMsg{loadReasons(todo, history), loadSubjects(unnamed, history)} }
}

// endedNotice names a job that left the queue since the last refresh.
func endedNotice(prev, s *snapshot) string {
	if prev == nil || s.queueErr != nil {
		return ""
	}
	queued := map[string]bool{}
	for _, g := range s.groups {
		queued[g.Key] = true
	}
	var done, failed []string
	for _, g := range prev.groups {
		if queued[g.Key] {
			continue
		}
		label := g.Key + " " + g.Name
		bad := false
		for _, e := range s.fails {
			key, _, _ := strings.Cut(e.ID, "_")
			bad = bad || key == g.Key
		}
		if bad {
			failed = append(failed, label)
		} else {
			done = append(done, label)
		}
	}
	var parts []string
	if len(failed) > 0 {
		parts = append(parts, red("failed: "+strings.Join(failed, ", ")))
	}
	if len(done) > 0 {
		parts = append(parts, green("ended: "+strings.Join(done, ", ")))
	}
	return strings.Join(parts, "  ")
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
		return taskRows(m.snap, m.array, taskOpts{m.slowest, m.reasons, m.subjects})
	}
	rows := jobRows(m.snap, listOpts{live: true, bars: m.width >= 110, folded: m.folded, filter: m.filter, reasons: m.reasons})
	if len(rows) == 0 && m.filter != "" {
		return []row{{text: "no job matches " + m.filter}}
	}
	if len(rows) == 0 {
		return []row{{text: "no jobs in the queue and no failures in the last 24 hours"}}
	}
	return rows
}

// locate returns the row of the selection. A job that is gone hands the
// selection to the row that took its place.
func (m *tui) locate(rows []row) int {
	if m.screen > screenTasks {
		return -1
	}
	sel := m.sel[m.screen]
	near, moved, first := -1, -1, -1
	for i, r := range rows {
		if r.key == "" {
			continue
		}
		if r.key == sel.key {
			m.pos[m.screen] = i
			return i
		}
		if r.id != "" && r.id == sel.id && moved < 0 {
			moved = i // the job went on to another section
		}
		if r.id != "" && first < 0 {
			first = i
		}
		if near < 0 || i <= m.pos[m.screen] {
			near = i
		}
	}
	switch {
	case moved >= 0:
		return moved
	case sel.key == "" && first >= 0:
		return first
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
		name := ""
		if e := m.snap.arrays[m.array]; len(e) > 0 {
			name = "  " + e[0].Name
		}
		lines = append(lines[:1], yellow("array "+m.array+name))
		if sum := taskSummary(m.snap, m.array, m.subjects); sum != "" {
			lines = append(lines, sum)
		}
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
	case m.plan != nil:
		return green("rerun "+m.plan.what+"?") + "  y yes  any other key no"
	case m.typing:
		return "filter: " + m.filter + "_" + dim("   enter keep  esc clear")
	case m.notice != "":
		return m.notice
	case m.screen == screenJobs && m.filter != "":
		return yellow("filter: "+m.filter) + dim("   esc clear  / change")
	case m.screen == screenLog:
		return dim("esc back  up/down scroll  g top  G follow")
	case m.screen == screenText:
		return dim("esc back  up/down scroll")
	case m.screen == screenTasks:
		return dim("esc back  enter log  s slowest first  y why  i io  x cancel  R rerun  r refresh  p pause")
	}
	return dim("enter open  l log  y why  i io  x cancel  R rerun failed  tab section  space fold  / filter  p pause  q quit")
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
