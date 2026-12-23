package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	panelFrom = 150 // screen width from which the selected job has a panel
	peekDelay = 200 * time.Millisecond
	peekLines = 2000
)

// peek is what the panel shows of a job beyond the snapshot.
type peek struct {
	task string // whose log it is
	path string
	log  []string
	use  string // report on CPU and memory, for ended jobs
	at   time.Time
}

type (
	peekTickMsg struct{ seq int }
	peekMsg     struct {
		id string
		peek
	}
)

func (m *tui) hasPanel() bool {
	return m.width >= panelFrom && m.snap != nil && m.screen <= screenForm
}

// listWidth is the room for the list, without the panel.
func (m *tui) listWidth() int {
	if m.hasPanel() {
		if m.split == 0 {
			return max(104, m.width*52/100)
		}
		return min(max(50, m.width*m.split/100), m.width-40)
	}
	return m.width
}

// rowWidth leaves out the mark of the selection and a gap before the panel.
func (m *tui) rowWidth() int {
	if m.hasPanel() {
		return m.listWidth() - 3
	}
	return m.width - 2
}

func (m *tui) selected() row {
	rows := m.rows()
	if at := m.locate(rows); at >= 0 {
		return rows[at]
	}
	return row{}
}

// follow loads the panel when the selection has rested on another job for a
// moment, and again with each snapshot while that job is running.
func (m *tui) follow(msg tea.Msg) tea.Cmd {
	if !m.hasPanel() {
		return nil
	}
	if tick, ok := msg.(peekTickMsg); ok {
		if tick.seq != m.peekSeq {
			return nil
		}
		return m.loadPeek(m.peekID)
	}
	id := m.target()
	if id != m.peekID {
		m.peekID = id
		m.peekSeq++
		m.sideAt = 0
		seq := m.peekSeq
		return tea.Tick(peekDelay, func(time.Time) tea.Msg { return peekTickMsg{seq} })
	}
	if _, fresh := msg.(snapMsg); fresh {
		return m.loadPeek(id)
	}
	return nil
}

func (m *tui) loadPeek(id string) tea.Cmd {
	if kind, _, other := strings.Cut(id, " "); other {
		if kind == "node" || kind == "script" {
			return m.loadText(id)
		}
		return nil
	}
	e, ok := peekEntry(m.snap, id)
	if !ok || m.peeking {
		return nil
	}
	old, known := m.peeks[id]
	known = known && old.task == e.ID
	live := e.State == "RUNNING"
	if known && !live && old.use != "" {
		return nil // ended jobs never change
	}
	m.peeking = true
	history := append(append([]acctEntry{}, m.snap.arrays[m.array]...), m.snap.acct...)
	return func() tea.Msg {
		p := peek{task: e.ID, path: old.path}
		if !known {
			p.path = logFinder(history)(e)
		}
		if p.path != "" {
			p.log, _ = tailLines(p.path, 128<<10)
			p.log = p.log[max(0, len(p.log)-peekLines):]
		}
		if !live {
			p.use = "-"
			if text, err := effOutput(id); err == nil {
				p.use, _, _ = strings.Cut(text, "\n\n") // the timeline is on its own screen
			}
		}
		return peekMsg{id, p}
	}
}

// peekEntry picks the task that says most about a job: the running one, else
// the newest failure, else the newest one that ended.
func peekEntry(s *snapshot, id string) (best acctEntry, ok bool) {
	if id == "" {
		return best, false
	}
	entries := append(append([]acctEntry{}, s.arrays[strings.SplitN(id, "_", 2)[0]]...), s.acct...)
	for _, g := range s.groups {
		for _, t := range g.Tasks {
			if g.Key != id && t.ID != id {
				continue
			}
			for _, e := range entries {
				if e.ID == t.ID {
					e.State = "RUNNING"
					return e, true
				}
			}
			return acctEntry{ID: t.ID, Raw: t.Raw, State: "RUNNING"}, true
		}
	}
	for _, e := range entries {
		key, _, _ := strings.Cut(e.ID, "_")
		if e.ID != id && key != id || e.State == "PENDING" || e.State == "RUNNING" {
			continue
		}
		bad, worst := isFailState(e.State), isFailState(best.State)
		if !ok || bad && !worst || bad == worst && e.End > best.End {
			best, ok = e, true
		}
	}
	return best, ok
}

// panel describes the selected job in the given room.
func (m *tui) panel(id string, width, height int) []string {
	m.logRow = -1
	if id == "" {
		return nil
	}
	var out []string
	add := func(label, value string) {
		if value == "" {
			return
		}
		for i, l := range strings.Split(ansi.Wrap(value, max(10, width-10), ""), "\n") {
			if i > 0 {
				label = ""
			}
			out = append(out, dim(fmt.Sprintf("%-10s", label))+l)
		}
	}
	title := func(text string) { out = append(out, "", cyan(text)) }

	key, _, isTask := strings.Cut(id, "_")
	e, known := peekEntry(m.snap, id)
	var g *jobGroup
	for _, other := range m.snap.groups {
		if other.Key == key {
			g = other
		}
	}
	name := e.Name
	if g != nil {
		name = g.Name
	}
	out = append(out, yellow(id)+"  "+name)
	add("note", m.notes[key])
	add("subject", m.subjects[id])

	const wide = 20
	failed := known && isFailState(e.State)
	switch {
	case g != nil && known && e.State == "RUNNING":
		t := g.Tasks[0]
		for _, other := range g.Tasks {
			if other.ID == e.ID {
				t = other
			}
		}
		if !isTask && g.Total > 1 {
			text := share(int64(g.Done), int64(g.Total), wide, green) + fmt.Sprintf("  %d of %d done, %d running", g.Done, g.Total, g.Run)
			if g.Pend > 0 {
				text += fmt.Sprintf(", %d waiting", g.Pend)
			}
			if g.Failed > 0 {
				text += ", " + red(fmt.Sprintf("%d failed", g.Failed))
			}
			add("tasks", text)
			add("times", taskSummary(m.snap, key, m.subjects))
		}
		u, sampled := g.Usage, g.Sampled > 0
		if isTask {
			u, sampled = m.snap.usage[t.Raw], true
		}
		spent, left := elapsedSec(t.Elapsed), leftSec(t.Left)
		text := t.Elapsed + " so far, " + t.Left + " left"
		if left < 1<<62 && spent+left > 0 {
			text = level(spent, spent+left, share(spent, spent+left, wide, heat(spent, spent+left))) + "  " + text
		}
		add("time", text)
		if u.Ending {
			add("state", "work is over, waiting for Slurm to close the job")
		} else {
			add("memory", memText(u.RSS, memKib(g.Mem), wide))
		}
		if sampled && !u.Ending {
			cpus := max(1, g.Cpus)
			add("cpu", share(int64(u.Cores*100), int64(cpus)*100, wide, cyan)+fmt.Sprintf("  %.1f of %s busy on average", u.Cores, plural(cpus, "CPU")))
		}
		add("node", t.Node+", "+g.Part)
	case g != nil && !known:
		add("waiting", g.waits())
		add("request", fmt.Sprintf("%s, %s on %s", plural(g.Cpus, "CPU"), shortMem(memKib(g.Mem)), g.Part))
	case known:
		state := strings.ToLower(strings.ReplaceAll(e.State, "_", " "))
		if failed {
			state = red(state)
		}
		add("state", state+"  "+endTime(e.End)+", after "+fmtSec(elapsedSec(e.Elapsed)))
		add("memory", memText(e.RSS, memKib(e.reqMem()), wide))
		cpus, _ := strconv.Atoi(e.Cpus)
		add("request", fmt.Sprintf("%s, %s on %s", plural(cpus, "CPU"), e.Limit, e.Part))
	}

	if failed {
		title("ERROR")
		lines := strings.Split(ansi.Wrap(shortReason(e, m.reasons), width, ""), "\n")
		for _, l := range lines[:min(len(lines), 8)] {
			out = append(out, red(l))
		}
	}
	p, loaded := m.peeks[id]
	if loaded && len(p.use) > 1 {
		title("USAGE") // its first line repeats the name
		for _, l := range strings.Split(strings.TrimSpace(p.use), "\n")[1:] {
			if label, value, _ := strings.Cut(l, " "); label == "-" {
				out = append(out, strings.Split(ansi.Wrap(l, width, ""), "\n")...)
			} else if label != "memory" {
				add(label, strings.TrimSpace(value))
			}
		}
	}
	switch room := height - len(out) - 2; {
	case !known:
	case !loaded:
		out = append(out, "", dim("reading the log..."))
	case p.path == "":
		out = append(out, "", dim("no log found"))
	case room > 0:
		m.sideLog = true
		m.sideAt = min(m.sideAt, max(0, len(p.log)-room))
		end := len(p.log) - m.sideAt
		where := dim(filepath.Base(p.path))
		if m.sideAt > 0 {
			where += yellow(fmt.Sprintf("  %d lines below, J goes down", m.sideAt))
		}
		m.logRow = len(out) + 1
		title("LOG OF " + p.task + "  " + where)
		m.sideText = p.log[max(0, end-room):end]
		for _, l := range m.sideText {
			l = ansi.Truncate(l, width, "…")
			if isTrouble(l) {
				l = red(l)
			}
			out = append(out, l)
		}
	}
	return out[:min(len(out), height)]
}

// beside puts the panel to the right of the list.
func beside(list, panel []string, listWidth, height int) []string {
	out := make([]string, height)
	for i := range out {
		left, right := "", ""
		if i < len(list) {
			left = ansi.Truncate(list[i], listWidth-1, "…")
		}
		if i < len(panel) {
			right = panel[i]
		}
		out[i] = left + strings.Repeat(" ", listWidth-ansi.StringWidth(left)) + dim("│ ") + right
	}
	return out
}
