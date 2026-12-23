package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

const logViewBytes = 1 << 20

// logView is what the log screen knows beyond the visible lines.
type logView struct {
	raw     []string // whole lines of the log
	starts  []int    // where each of them begins on screen, once wrapped
	size    int64
	written time.Time
	find    string
	hit     int // line of the current match, -1 for none
	wrap    bool
}

func readLog(seq int, path string, size int64, written time.Time) tea.Cmd {
	return func() tea.Msg {
		info, err := os.Stat(path)
		if err != nil {
			return logMsg{seq: seq, path: path, err: err}
		}
		msg := logMsg{seq: seq, path: path, size: info.Size(), written: info.ModTime()}
		if msg.size == size && msg.written.Equal(written) {
			msg.same = true
			return msg
		}
		msg.lines, msg.err = tailLines(path, logViewBytes)
		return msg
	}
}

func (m *tui) showLog(msg logMsg) tea.Cmd {
	if msg.seq != m.seq {
		return nil
	}
	if msg.err != nil {
		m.log.raw, m.log.size = []string{msg.err.Error()}, -1
		m.layout()
		if m.logPath == "" {
			return nil
		}
		msg.path = m.logPath // try again in a second
	} else if !msg.same && (m.pick == nil || !m.pick.held) {
		before := len(m.lines)
		m.log.raw, m.log.size, m.log.written = msg.lines, msg.size, msg.written
		m.layout()
		if m.scroll > 0 && len(m.lines) > before {
			m.scroll += len(m.lines) - before // keep the text in place while the log grows
		}
	}
	m.logPath = msg.path
	seq := m.seq
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return logTickMsg{seq} })
}

// layout turns the lines of the log into lines of the screen. Errors are red
// and matches of the search yellow.
func (m *tui) layout() {
	m.pick = nil // its lines are numbered anew
	m.lines, m.log.starts = nil, m.log.starts[:0]
	find := strings.ToLower(m.log.find)
	for i, line := range m.log.raw {
		m.log.starts = append(m.log.starts, len(m.lines))
		paint := func(s string) string { return s }
		switch {
		case i == m.log.hit:
			paint = func(s string) string { return color("\x1b[7m", s) }
		case find != "" && strings.Contains(strings.ToLower(line), find):
			paint = yellow
		case isTrouble(line):
			paint = red
		}
		parts := []string{line}
		if m.log.wrap {
			parts = strings.Split(ansi.Hardwrap(line, max(10, m.width), true), "\n")
		}
		for _, p := range parts {
			m.lines = append(m.lines, paint(p))
		}
	}
	m.scroll = min(m.scroll, max(0, len(m.lines)-m.bodyHeight()))
}

func isTrouble(line string) bool {
	return exceptionRe.MatchString(strings.TrimSpace(line)) || troubleRe.MatchString(line)
}

// jump goes to the next line that passes, and starts over at the end.
func (m *tui) jump(step int, pass func(string) bool) bool {
	n := len(m.log.raw)
	at := m.log.hit
	if at < 0 || at >= n {
		at = n // the search begins at the newest line
		if step > 0 {
			at = -1
		}
	}
	for range n {
		at = (at + step + n) % n
		if pass(m.log.raw[at]) {
			m.log.hit = at
			m.layout()
			height := m.bodyHeight()
			m.scroll = min(max(0, len(m.lines)-m.log.starts[at]-height/2-1), max(0, len(m.lines)-height))
			return true
		}
	}
	return false
}

func (m *tui) findNext(step int) {
	find := strings.ToLower(m.log.find)
	if find == "" {
		m.notice = "press / to search"
	} else if !m.jump(step, func(s string) bool { return strings.Contains(strings.ToLower(s), find) }) {
		m.notice = yellow("not found: " + m.log.find)
	}
}

func (m *tui) keyFind(k string) {
	switch k {
	case "enter":
		m.typing = false
		m.log.hit = -1
		if m.log.find != "" {
			m.findNext(-1)
		}
	case "esc":
		m.typing, m.log.find, m.log.hit = false, "", -1
		m.layout()
	default:
		m.log.find = editText(m.log.find, k)
		m.log.hit = -1
		m.layout()
	}
}

// keyLog handles the keys that only the log screen has.
func (m *tui) keyLog(k string) (tea.Cmd, bool) {
	switch k {
	case "/":
		m.typing, m.log.find = true, ""
	case "n":
		m.findNext(-1)
	case "N":
		m.findNext(1)
	case "e":
		if !m.jump(-1, isTrouble) {
			m.notice = "no line here sounds like an error"
		}
	case "w":
		m.log.wrap = !m.log.wrap
		m.layout()
	case "[", "]":
		return m.nextLog(k == "]"), true
	case "c":
		if m.logPath != "" {
			m.notice = "copied " + m.logPath
			return tea.SetClipboard(m.logPath), true
		}
	case "o":
		if m.logPath != "" {
			return tea.ExecProcess(exec.Command("less", "-R", "--", m.logPath), func(err error) tea.Msg { return leftMsg{err} }), true
		}
	default:
		return nil, false
	}
	return nil, true
}

// nextLog opens the log of the next job or task of the list behind.
func (m *tui) nextLog(down bool) tea.Cmd {
	k := "up"
	if down {
		k = "down"
	}
	m.screen = m.back
	rows := m.rows()
	before := m.locate(rows)
	m.keyList(k)
	at := m.locate(rows)
	if at < 0 || at == before || rows[at].id == "" {
		m.screen = screenLog
		m.notice = "no further job in this direction"
		return nil
	}
	return m.openLog(rows[at].id)
}

func (m *tui) logTitle() string {
	if m.logPath == "" {
		return m.title
	}
	title := yellow(m.title) + "  " + filepath.Base(m.logPath)
	if m.log.size < 0 {
		return title
	}
	title += dim("  ·  " + hbytesB(m.log.size))
	if m.log.size > logViewBytes {
		title += dim(", last " + hbytesB(logViewBytes) + " shown")
	}
	title += dim("  ·  written " + ago(time.Since(m.log.written)))
	if m.scroll > 0 {
		title += yellow(fmt.Sprintf("  ·  %d lines above the end", m.scroll))
	}
	return title
}

func ago(d time.Duration) string {
	switch s := int64(max(0, d).Seconds()); {
	case s < 5:
		return "just now"
	case s < 120:
		return fmt.Sprintf("%d s ago", s)
	case s < 7200:
		return fmt.Sprintf("%d min ago", s/60)
	case s < 172800:
		return fmt.Sprintf("%d h ago", s/3600)
	default:
		return fmt.Sprintf("%d days ago", s/86400)
	}
}
