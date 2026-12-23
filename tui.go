package main

import (
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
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
	screenPick         // scripts to submit
	screenNodes        // nodes and partitions
	screenForm
	screenLog
	screenText // output of why or io
)

type (
	snapMsg    struct{ s *snapshot }
	refreshMsg struct{ gen int }
	logTickMsg struct{ seq int }
	logMsg     struct {
		seq     int
		path    string
		lines   []string
		size    int64
		written time.Time
		same    bool // nothing new since the last look
		err     error
	}
	textMsg struct {
		seq  int
		text string
	}
	leftMsg    struct{ err error } // back from another program
	reasonsMsg struct{ found, subjects map[string]string }
	notesMsg   map[string]string
	planMsg    struct {
		plan     *rerunPlan
		problems []string
		err      error
	}
	submittedMsg struct {
		id  string
		err error
	}
	cancelMsg struct {
		id  string
		err error
	}
)

// question waits for a y before it runs something.
type question struct {
	text string
	yes  tea.Cmd
}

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
	sel    [4]row
	pos    [4]int // last row of the selection, used when the job is gone
	top    [4]int // first visible row

	seq     int // drops answers for a screen that was left
	title   string
	logPath string
	lines   []string
	scroll  int // lines above the end

	log     logView
	reload  func() tea.Msg // runs the text screen again
	cluster *cluster

	program program
	restart bool

	templates []template
	form      *form
	build     bool // start with the builder
	mouseOff  bool

	folded     map[string]bool
	all        map[string]bool // sections shown in full
	filter     string
	typing     bool              // the filter is being typed
	reasons    map[string]string // errors from logs; ended jobs never change
	subjects   map[string]string // by task ID
	notes      map[string]string // by job ID
	slowest    bool
	readingLog bool
	peekID     string // job in the panel
	peekSeq    int
	peeking    bool
	peeks      map[string]peek
	sideAt     int  // lines that the panel is scrolled
	sideLog    bool // from the end, because it shows a log
	split      int  // width of the list in percent, 0 for automatic
	dragging   bool
	pick       *pick    // text selected with the mouse
	sideDrawn  []string // the panel on screen
	sideText   []string // its visible log lines, not cut off
	logRow     int      // of the panel, where the log begins; -1 for none
	box        rect     // the pop-up
	drawn      []string // the last screen
	text       string   // of the pop-up, before it is wrapped
	formTop    int      // first line of the form on screen
	taskFolded map[string]bool
	clusterErr error
	clusterAt  time.Time
	triedAt    time.Time // snapshot whose running tasks were searched

	confirm string // job to cancel after y
	ask     *question
	notice  string
}

func cmdWatch(sec int) error {
	return openTUI(time.Duration(sec)*time.Second, false)
}

func openTUI(every time.Duration, build bool) error {
	initColors(true)
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("this view needs a terminal; use plain slurm in scripts")
	}
	sbatchNotes = io.Discard
	m := &tui{program: thisProgram(), every: every, build: build, width: 100, height: 24, folded: map[string]bool{}, all: map[string]bool{}, reasons: map[string]string{}, subjects: map[string]string{}, notes: map[string]string{}, peeks: map[string]peek{}}
	m.recall()
	m.restore()
	_, err := tea.NewProgram(m).Run()
	if m.restart && err == nil {
		return m.restartNow()
	}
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
	_, cmd := m.update(msg)
	if next := m.follow(msg); next != nil {
		cmd = tea.Batch(cmd, next)
	}
	return m, cmd
}

func (m *tui) update(msg tea.Msg) (_ tea.Model, cmd tea.Cmd) {
	switch msg := msg.(type) {
	case peekMsg:
		m.dropPick()
		m.peeking = false
		if more := len(msg.log) - len(m.peeks[msg.id].log); msg.id == m.peekID && m.sideLog && m.sideAt > 0 && more > 0 {
			m.sideAt += more // keep the text in place while the log grows
		}
		m.peeks[msg.id] = msg.peek
		if msg.id != m.peekID && m.snap != nil {
			return m, m.loadPeek(m.peekID) // the selection went on meanwhile
		}
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.pick = nil
		if m.screen == screenLog && len(m.log.raw) > 0 {
			m.layout()
		}
		if m.screen == screenText && m.text != "" {
			m.layoutText()
			m.scroll = max(0, len(m.lines)-m.bodyHeight())
		}
	case snapMsg:
		if m.pick != nil && m.pick.side {
			m.dropPick()
		}
		if m.build && m.snap == nil {
			m.build = false
			m.snap = msg.s
			defer func() { cmd = tea.Batch(cmd, m.openBuilder()) }()
		}
		ended := endedNotice(m.snap, msg.s)
		m.snap, m.loading = msg.s, false
		m.gen++
		if m.screen == screenNodes && time.Since(m.clusterAt) >= slowEvery {
			defer func() { cmd = tea.Batch(cmd, readCluster) }()
		}
		known := maps.Clone(m.notes)
		cmds := []tea.Cmd{m.readReasons(), func() tea.Msg { return notesMsg(loadNotes(known)) }}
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
	case notesMsg:
		maps.Copy(m.notes, msg)
	case refreshMsg:
		if cmd := m.maybeReload(); cmd != nil {
			return m, cmd
		}
		if msg.gen == m.gen && !m.paused {
			return m, m.refresh(false)
		}
	case logMsg:
		return m, m.showLog(msg)
	case leftMsg:
		m.notice = ""
		if msg.err != nil {
			m.notice = red(msg.err.Error())
		}
		return m, m.refresh(true)
	case clusterMsg:
		m.clusterErr = msg.err
		if msg.c != nil {
			m.cluster, m.clusterAt = msg.c, time.Now()
		}
	case logTickMsg:
		if msg.seq == m.seq {
			return m, readLog(m.seq, m.logPath, m.log.size, m.log.written)
		}
	case textMsg:
		if msg.seq == m.seq {
			top := max(0, len(m.lines)-m.scroll-m.bodyHeight())
			m.text = msg.text
			m.layoutText()
			m.scroll = max(0, len(m.lines)-m.bodyHeight()-top)
		}
	case planMsg:
		m.notice = ""
		if msg.err != nil {
			m.notice = yellow(msg.err.Error())
			break
		}
		text := "rerun " + msg.plan.what + "?"
		if len(msg.problems) > 0 {
			text = red("It would fail again: "+msg.problems[0]+". ") + green("Still "+text)
		}
		m.ask = &question{text, func() tea.Msg {
			id, err := msg.plan.run()
			return submittedMsg{id, err}
		}}
	case templatesMsg:
		m.templates = msg.list
	case tea.MouseClickMsg:
		return m, m.click(msg.Mouse())
	case tea.MouseMotionMsg:
		m.drag(msg.X)
		m.movePick(msg.Mouse())
	case tea.MouseReleaseMsg:
		if m.dragging {
			m.dragging = false
			m.remember()
		}
		return m, m.endPick()
	case tea.MouseWheelMsg:
		return m, m.wheel(msg.Mouse())
	case tea.PasteMsg:
		if m.screen == screenForm && m.ask == nil && m.form.at != submitAt {
			m.form.fields[m.form.at].value += strings.Join(strings.Fields(msg.Content), " ")
		}
	case submittedMsg:
		m.notice = green("submitted " + msg.id)
		if msg.id != "" && m.screen == screenForm {
			m.screen, m.filter = screenJobs, ""
		}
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
	marked := m.pick != nil && m.pick.moved
	m.pick = nil
	if marked && k == "esc" && m.ask == nil && m.confirm == "" {
		m.notice = ""
		return nil
	}
	if q := m.ask; q != nil {
		m.ask = nil
		if k != "y" && k != "Y" {
			m.notice = "nothing submitted"
			return nil
		}
		m.notice = "submitting..."
		return q.yes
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
		if m.screen == screenLog {
			m.keyFind(k)
		} else {
			m.keyFilter(k)
		}
		return nil
	}
	if m.screen == screenForm {
		return m.keyForm(k)
	}
	switch k {
	case "?":
		if m.screen == screenText {
			return m.key("esc")
		}
		if m.isList() {
			width, _ := m.popRoom()
			return m.openText("", "keys and mouse", func(string) (string, error) { return keyHelp(width), nil })
		}
		return nil
	case "m":
		m.mouseOff = !m.mouseOff
		m.notice = "mouse on"
		if m.mouseOff {
			m.notice = "mouse off: select text with it as usual, m turns it on again"
		}
		return nil
	case "p":
		m.paused = !m.paused
		if !m.paused {
			return m.refresh(false)
		}
		return nil
	case "r":
		if m.screen == screenText {
			return m.reload
		}
		if m.screen == screenNodes {
			delete(m.peeks, m.peekID)
			return tea.Batch(readCluster, m.loadPeek(m.peekID))
		}
		return m.refresh(true)
	case "J", "shift+down", "K", "shift+up", "<", ">", "=":
		if !m.hasPanel() {
			if m.isList() {
				m.notice = fmt.Sprintf("the panel needs a window of %d columns, this one has %d", panelFrom, m.width)
			}
			break
		}
		switch k {
		case "J", "shift+down":
			m.scrollSide(wheelStep)
		case "K", "shift+up":
			m.scrollSide(-wheelStep)
		case "<", ">":
			step := 5
			if k == "<" {
				step = -step
			}
			m.resize(m.listWidth()*100/m.width + step)
			m.remember()
		case "=":
			m.split = 0
			m.remember()
		}
		return nil
	}
	if m.screen == screenLog || m.screen == screenText {
		return m.keyText(k)
	}
	return m.keyList(k)
}

func (m *tui) keyText(k string) tea.Cmd {
	if m.screen == screenLog {
		if cmd, done := m.keyLog(k); done {
			return cmd
		}
	}
	if m.screen == screenText && k == "enter" {
		k = "esc"
	}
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
			if rows[i].key != "" {
				at = i
				count--
			}
		}
		if at >= 0 {
			m.sel[list], m.pos[list] = rows[at], at
		}
	}
	if (k == "left" || k == "right") && (list == screenJobs || list == screenTasks) && at >= 0 {
		if section, ok := strings.CutPrefix(rows[at].key, "#"); ok {
			folded := m.folded[section]
			if list == screenTasks {
				folded = m.taskFolded[section]
			}
			if folded == (k == "right") {
				m.fold(rows, at)
			}
			return nil
		}
	}
	switch k {
	case "q", "esc", "left", "h", "backspace":
		if list != screenJobs {
			m.screen, m.array, m.filter = screenJobs, "", ""
			return nil
		}
		if k == "q" {
			return tea.Quit
		}
		m.filter = ""
		return nil
	case "/":
		m.typing = list != screenTasks
		return nil
	case "f":
		if list == screenJobs || list == screenTasks {
			m.array = ""
			return m.openNodes()
		}
		return nil
	case "S":
		if list == screenJobs {
			m.ask = &question{"open a shell on a compute node of the default partition?", m.openShell()}
		}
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
	if list == screenTasks && k == "s" {
		m.slowest = !m.slowest
		m.sel[list], m.pos[list], m.top[list] = row{}, 0, 0
		return nil
	}
	if at < 0 {
		if k == "n" && list == screenJobs {
			return m.openBuilder()
		}
		return nil
	}
	if list == screenNodes {
		if k == "enter" || k == "right" {
			return m.openPlace(rows[at].id)
		}
		return nil
	}
	if section, ok := strings.CutPrefix(rows[at].key, "+"); ok && (k == "enter" || k == "right" || k == "space") {
		m.showAll(section, at)
		return nil
	}
	if (list == screenJobs || list == screenTasks) && (k == "space" || k == "enter" && rows[at].id == "") {
		m.fold(rows, at)
		return nil
	}
	if k == "n" && list == screenJobs {
		return m.openBuilder()
	}
	if list == screenPick {
		if k == "enter" || k == "right" {
			var i int
			fmt.Sscan(rows[at].id, &i)
			m.form = newForm(m.templates[i])
			m.screen = screenForm
		}
		return nil
	}
	id := rows[at].id
	if id == "" {
		return nil
	}
	switch k {
	case "enter", "right":
		if list == screenJobs && rows[at].array {
			m.screen, m.array, m.taskFolded = screenTasks, id, nil
			m.sel[screenTasks], m.pos[screenTasks], m.top[screenTasks] = row{}, 0, 0
			m.again = m.loading // the running one does not know this array yet
			return tea.Batch(m.refresh(false), m.readReasons())
		}
		return m.openLog(id)
	case "l":
		return m.openLog(id)
	case "i":
		return m.openText(id, "io", ioOutput)
	case "u":
		return m.openText(id, "usage", func(id string) (string, error) { return effOutput(id) })
	case "y":
		return m.openText(id, "why", whyOutput)
	case "R":
		m.notice = "looking up " + id + "..."
		return func() tea.Msg {
			p, err := planRerun(id)
			if err != nil {
				return planMsg{err: err}
			}
			return planMsg{plan: p, problems: p.problems()}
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
	default:
		m.filter = editText(m.filter, k)
	}
}

// showAll shows the rest of a section, or hides it. The selection goes to the
// first job that was hidden.
func (m *tui) showAll(section string, at int) {
	m.all[section] = !m.all[section]
	if !m.all[section] {
		return
	}
	for i, r := range m.rows() {
		if i >= at && r.id != "" {
			m.sel[screenJobs], m.pos[screenJobs] = r, i
			return
		}
	}
}

// fold opens or closes the section that row at belongs to.
func (m *tui) fold(rows []row, at int) {
	for at > 0 && !strings.HasPrefix(rows[at].key, "#") {
		at--
	}
	section, ok := strings.CutPrefix(rows[at].key, "#")
	if ok && m.screen == screenTasks {
		if m.taskFolded == nil {
			m.taskFolded = map[string]bool{}
		}
		m.taskFolded[section] = !m.taskFolded[section]
		m.sel[screenTasks], m.pos[screenTasks] = rows[at], at
	} else if ok {
		m.folded[section] = !m.folded[section]
		m.sel[screenJobs], m.pos[screenJobs] = rows[at], at
		m.remember()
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
	m.title, m.lines, m.text, m.scroll, m.logPath = title, []string{dim("loading...")}, "", 0, ""
	m.log = logView{hit: -1, find: m.log.find, wrap: m.log.wrap}
	return m.seq
}

func (m *tui) openLog(id string) tea.Cmd {
	seq := m.open(screenLog, "log of "+id)
	return func() tea.Msg {
		path, err := cmdLogPath(id)
		if err != nil {
			return logMsg{seq: seq, err: err}
		}
		return readLog(seq, path, -1, time.Time{})()
	}
}

func (m *tui) openText(id, name string, f func(string) (string, error)) tea.Cmd {
	seq := m.open(screenText, strings.TrimSpace(name+" "+id))
	m.reload = func() tea.Msg {
		out, err := f(id)
		if err != nil {
			out = red(err.Error())
		}
		return textMsg{seq, out}
	}
	return m.reload
}

// openShell leaves the screen to an interactive session until it ends.
func (m *tui) openShell() tea.Cmd {
	args := shellArgs(nil)
	c := exec.Command(args[0], args[1:]...)
	c.Env = cleanEnv()
	return tea.ExecProcess(c, func(err error) tea.Msg {
		if _, exited := err.(*exec.ExitError); exited {
			err = nil // the status of the last command in that shell
		}
		return leftMsg{err}
	})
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

// isList tells whether the screen is a list with a selection.
func (m *tui) isList() bool { return m.screen <= screenNodes }

func (m *tui) rows() []row {
	switch {
	case m.screen == screenPick:
		return m.pickRows()
	case m.screen == screenNodes:
		return m.nodeRows()
	case m.snap == nil:
		return []row{{text: dim("asking Slurm...")}}
	case m.screen == screenTasks:
		return taskRows(m.snap, m.array, taskOpts{m.slowest, m.reasons, m.subjects, m.rowWidth(), m.hasPanel(), m.taskFolded})
	}
	rows := jobRows(m.snap, listOpts{live: true, bars: m.rowWidth() >= 84, folded: m.folded, all: m.all, filter: m.filter, reasons: m.reasons, width: m.rowWidth(), height: m.bodyHeight()})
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
	if !m.isList() {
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
		lines = headerLines(m.snap, m.width)
	}
	if m.paused {
		lines[0] = yellow("PAUSED ") + lines[0]
	}
	crumb := ""
	switch m.screen {
	case screenTasks:
		name := ""
		if e := m.snap.arrays[m.array]; len(e) > 0 {
			name = "  " + e[0].Name
		}
		crumb = yellow("array "+m.array) + bold(name)
		if sum := taskSummary(m.snap, m.array, m.subjects); sum != "" {
			crumb += dim("  │  ") + sum
		}
	case screenPick:
		crumb = yellow("new job") + "  choose a script, or a job from before"
	case screenNodes:
		crumb = yellow("nodes and partitions")
	case screenForm:
		crumb = yellow("new job") + "  " + bold(m.form.from.script)
	case screenLog:
		crumb = m.logTitle()
	}
	if crumb != "" {
		lines = lines[:1]
		if m.height >= 30 {
			lines = append(lines, "")
		}
		lines = append(lines, cyan("‹ back")+"  "+crumb)
	}
	return append(lines, "")
}

func (m *tui) confirmText() string {
	what := m.confirm
	if m.snap != nil {
		for _, g := range m.snap.groups {
			if g.Key == m.confirm && g.isArray() {
				what += fmt.Sprintf(" (all %d running and %d waiting tasks)", g.Run, g.Pend)
			}
		}
	}
	return what
}

func (m *tui) footer() string {
	switch {
	case m.confirm != "":
		return red("cancel "+m.confirmText()+"?") + "  y yes  any other key no"
	case m.ask != nil:
		return green(m.ask.text) + "  y yes  any other key no"
	case m.typing && m.screen == screenLog:
		return "search: " + m.log.find + "_" + dim("   enter go  esc clear")
	case m.typing:
		return "filter: " + m.filter + "_" + dim("   enter keep  esc clear")
	case m.notice != "":
		return m.notice
	case m.screen == screenForm:
		return hints("up/down", "field", "left/right", "change, or type", "enter", "next", "ctrl+s", "submit", "ctrl+u", "undo", "esc", "back")
	case (m.screen == screenJobs || m.screen == screenPick || m.screen == screenNodes) && m.filter != "":
		return yellow("filter: "+m.filter) + "   " + hints("esc", "clear", "/", "change")
	case m.screen == screenLog:
		return hints("esc", "back", "G", "follow", "/", "search", "n", "older", "N", "newer", "e", "error", "[", "job above", "]", "job below", "w", "wrap", "c", "copy path", "o", "less")
	case m.screen == screenNodes:
		return hints("esc", "back", "enter", "larger", "/", "filter", "r", "refresh", "J K", "scroll right side", "< >", "resize")
	case m.screen == screenPick:
		return hints("esc", "back", "enter", "choose", "/", "filter")
	case m.screen == screenTasks:
		return hints("?", "all keys", "esc", "back", "enter", "log", "s", "slowest first", "y", "why", "u", "usage", "i", "io", "x", "cancel", "R", "rerun", "r", "refresh", "p", "pause")
	}
	keys := hints("?", "all keys", "q", "quit", "enter", "open", "l", "log", "y", "why", "n", "new job", "f", "nodes", "/", "filter", "x", "cancel", "R", "rerun", "u", "usage", "S", "shell")
	if m.hasPanel() {
		keys += "  " + hints("J K", "scroll right side", "< >", "resize")
	}
	return keys
}

// bodyHeight is the room between the header and the last two lines, or that
// in the pop-up.
func (m *tui) bodyHeight() int {
	if m.screen == screenText {
		_, height := m.popRoom()
		return height
	}
	return max(1, m.height-len(m.header())-2)
}

// about is the full error of a failed job, or the note of another one.
func (m *tui) about(r row) string {
	if strings.HasPrefix(r.key, "fail ") || m.screen == screenTasks && r.id != "" {
		if e, ok := peekEntry(m.snap, r.id); ok && isFailState(e.State) {
			return red(shortReason(e, m.reasons))
		}
	}
	if note := m.notes[r.id]; note != "" {
		return dim("note: " + note)
	}
	return ""
}

func (m *tui) View() tea.View {
	var lines []string
	if m.screen == screenText {
		m.screen = m.back
		lines = m.draw()
		m.screen = screenText
		lines = m.textPopup(lines)
	} else {
		lines = m.draw()
	}
	if m.height >= 12 {
		if m.confirm != "" {
			lines = m.questionPopup(lines, "Cancel "+m.confirmText()+"?")
		} else if m.ask != nil {
			lines = m.questionPopup(lines, m.ask.text)
		}
	}
	m.drawn = lines
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	if !m.mouseOff {
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

// draw fills the screen without pop-ups.
func (m *tui) draw() []string {
	header, height, note := m.header(), m.bodyHeight(), ""
	lines := append([]string{}, header...)
	if m.isList() {
		rows := m.rows()
		at := m.locate(rows)
		if (m.screen == screenJobs || m.screen == screenTasks) && at >= 0 && !m.hasPanel() {
			note = m.about(rows[at])
		}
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
		if m.screen == screenTasks {
			if text := m.overview(m.rowWidth()); len(text) > 0 && height-(len(lines)-len(header)) > len(text) {
				lines = append(lines, "")
				for _, l := range text {
					lines = append(lines, "  "+l)
				}
			}
		}
		if m.hasPanel() {
			w := m.listWidth()
			lines = append(lines[:len(header)], beside(lines[len(header):], m.panelLines(m.width-w-2, height), w, height)...)
		} else {
			for i := len(header); i < len(lines); i++ {
				lines[i] = ansi.Truncate(lines[i], m.width, "…")
			}
		}
	} else if m.screen == screenForm {
		view := m.formView(m.rowWidth())
		at := 0
		for i, l := range view {
			if l.field == m.form.at {
				at = i
			}
		}
		m.formTop = max(0, min(at-height/2, len(view)-height))
		var text []string
		for _, l := range view[m.formTop:min(len(view), m.formTop+height)] {
			text = append(text, l.text)
		}
		if m.hasPanel() {
			w := m.listWidth()
			text = beside(text, m.panelLines(m.width-w-2, height), w, height)
		}
		lines = append(lines, text...)
	} else {
		end := len(m.lines) - m.scroll
		for i := max(0, end-height); i < end; i++ {
			lines = append(lines, m.paintPick(i, m.lines[i]))
		}
	}
	for len(lines) < m.height-1 {
		lines = append(lines, "")
	}
	// The line above the keys is free, and keeps the table whole.
	if at := m.height - 2; note != "" && at >= 0 && lines[at] == "" {
		lines[at] = note
	}
	lines = append(lines[:max(0, min(len(lines), m.height-1))], m.footer())
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], m.width, "")
	}
	return lines
}

const logTailBytes = 256 << 10

// tailLines returns the last lines of a log, at most limit bytes of it.
func tailLines(path string, limit int64) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	start := max(0, info.Size()-limit)
	data, err := io.ReadAll(io.NewSectionReader(f, start, limit))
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
