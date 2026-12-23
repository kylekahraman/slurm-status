package main

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// rect is where the pop-up was drawn, for the mouse.
type rect struct{ x, y, w, h int }

func (r rect) has(x, y int) bool { return x >= r.x && x < r.x+r.w && y >= r.y && y < r.y+r.h }

func bold(s string) string   { return color("\x1b[1m", s) }
func button(s string) string { return color("\x1b[7m", " "+s+" ") }

// popRoom is the most text that fits into a pop-up.
func (m *tui) popRoom() (width, height int) { return max(20, m.width-10), max(1, m.height-6) }

var trackRe = regexp.MustCompile(regexp.QuoteMeta(ansiTrack) + "■+")

// overlay draws a box over a greyed screen.
func (m *tui) overlay(lines []string, title string, body []string, wide int, hint string) []string {
	w := max(wide, ansi.StringWidth(title)+4, ansi.StringWidth(hint)+4, 24)
	for _, l := range body {
		w = max(w, ansi.StringWidth(l))
	}
	w = min(w, max(1, m.width-6))
	m.box = rect{(m.width - w - 4) / 2, max(0, (len(lines)-len(body)-2)/2), w + 4, len(body) + 2}
	edge := func(left, text, right string, paint func(string) string) string {
		text = ansi.Truncate(text, w-2, "…")
		return cyan(left+"─ ") + paint(text) + cyan(" "+strings.Repeat("─", max(0, w-1-ansi.StringWidth(text)))+right)
	}
	out := make([]string, len(lines))
	for y, l := range lines {
		plain := ansi.Strip(trackRe.ReplaceAllStringFunc(l, func(t string) string {
			return strings.Repeat("·", strings.Count(t, "■")) // without color it would look full
		}))
		in := y - m.box.y
		if in < 0 || in >= m.box.h {
			out[y] = dim(plain)
			continue
		}
		var mid string
		switch in {
		case 0:
			mid = edge("╭", title, "╮", bold)
		case m.box.h - 1:
			mid = edge("╰", hint, "╯", dim)
		default:
			text := ansi.Truncate(body[in-1], w, "…")
			mid = cyan("│ ") + text + strings.Repeat(" ", w-ansi.StringWidth(text)) + cyan(" │")
		}
		left := ansi.Cut(plain, 0, m.box.x)
		out[y] = dim(left+strings.Repeat(" ", m.box.x-ansi.StringWidth(left))) + mid + dim(ansi.Cut(plain, m.box.x+m.box.w, m.width))
	}
	return out
}

// textPopup shows the output of a command over the screen it was asked from.
func (m *tui) textPopup(lines []string) []string {
	_, height := m.popRoom()
	wide := 0
	for _, l := range m.lines {
		wide = max(wide, ansi.StringWidth(l))
	}
	end := len(m.lines) - m.scroll
	hint := "esc or a click outside closes"
	if len(m.lines) > height {
		hint = fmt.Sprintf("up/down scroll, %d lines below  ·  %s", m.scroll, hint)
	}
	return m.overlay(lines, m.title, m.lines[max(0, end-height):max(0, end)], wide, hint)
}

// question is the pop-up that waits for a yes.
func (m *tui) questionPopup(lines []string, text string) []string {
	width, _ := m.popRoom()
	body := append([]string{""}, strings.Split(ansi.Wrap(text, min(80, width), ""), "\n")...)
	return m.overlay(lines, "Sure?", append(body, "", button("y yes")+"  "+button("n no"), ""), 0, "any other key means no")
}

func (m *tui) layoutText() {
	width, _ := m.popRoom()
	m.lines = nil
	for _, l := range strings.Split(strings.TrimRight(m.text, "\n"), "\n") {
		m.lines = append(m.lines, strings.Split(ansi.Wrap(l, width, ""), "\n")...)
	}
}

// wordAt is the text under the pointer. Words belong together unless two
// spaces or a line stand between them.
func (m *tui) wordAt(x, y int) string {
	if y < 0 || y >= len(m.drawn) {
		return ""
	}
	line := []rune(ansi.Strip(m.drawn[y]))
	gap := func(i int) bool {
		if i < 0 || i >= len(line) || line[i] == '│' {
			return true
		}
		return line[i] == ' ' && (i == 0 || i == len(line)-1 || line[i-1] == ' ' || line[i+1] == ' ' || line[i-1] == '│' || line[i+1] == '│')
	}
	if gap(x) { // the edge of a button belongs to it
		if x++; gap(x) {
			if x -= 2; gap(x) {
				return ""
			}
		}
	}
	from, to := x, x
	for !gap(from - 1) {
		from--
	}
	for !gap(to + 1) {
		to++
	}
	return string(line[from : to+1])
}

// clickTop makes the top bar and the way back work with the mouse.
func (m *tui) clickTop(word string) tea.Cmd {
	if word == "‹ back" {
		return m.key("esc")
	}
	if m.screen == screenForm || m.snap == nil {
		return nil // a job that is being put together must not get lost
	}
	section := ""
	switch {
	case word == "SLURM":
		m.toJobs()
	case strings.HasPrefix(word, "cluster "):
		return m.openNodes()
	case strings.HasPrefix(word, "disk "):
		return m.openText("", "disk space", diskOutput)
	case strings.HasSuffix(word, " running"), strings.HasPrefix(word, "reserved "):
		section = "RUNNING"
	case strings.HasSuffix(word, " queued"):
		section = "QUEUED"
	case strings.HasSuffix(word, " done"):
		section = "DONE"
	case strings.HasSuffix(word, " failed"):
		section = "FAILED"
	}
	if section != "" {
		m.toJobs()
		for i, r := range m.rows() {
			if r.key == "#"+section {
				m.sel[screenJobs], m.pos[screenJobs] = r, i
			}
		}
	}
	return nil
}

func (m *tui) toJobs() {
	m.screen, m.array, m.filter = screenJobs, "", ""
	m.seq++ // a log that was open stops reading
}

// clickHint presses the key that a hint in the last line names.
func (m *tui) clickHint(word string) tea.Cmd {
	k, label, _ := strings.Cut(word, " ")
	if m.typing || label == "" || len(k) > 1 && k != "enter" && k != "esc" && !strings.HasPrefix(k, "ctrl+") {
		return nil
	}
	if len(label) > 1 && label[1] == ' ' {
		return nil // two keys, such as J K
	}
	return m.key(k)
}

// hints shows keys brighter than what they do.
func hints(pairs ...string) string {
	var parts []string
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, pairs[i]+" "+dim(pairs[i+1]))
	}
	return strings.Join(parts, "  ")
}

func diskOutput(string) (string, error) {
	var b strings.Builder
	for _, p := range fsPaths() {
		b.WriteString(cyan(p) + "\n")
		for _, kind := range []struct{ flag, label string }{{"-k", "space"}, {"-i", "files"}} {
			lines := strings.Split(strings.TrimSpace(runCmd(5*time.Second, "df", "-P", kind.flag, p)), "\n")
			if len(lines) < 2 {
				continue
			}
			f := strings.Fields(lines[1])
			if len(f) < 6 {
				continue
			}
			var total, used, free int64
			fmt.Sscan(f[1]+" "+f[2]+" "+f[3], &total, &used, &free)
			if used+free <= 0 {
				continue
			}
			text := fmt.Sprintf("%s used, %s free", shortMem(used), shortMem(free))
			if kind.flag == "-i" {
				text = fmt.Sprintf("%.1f of %.1f million", float64(used)/1e6, float64(used+free)/1e6)
			}
			b.WriteString(dim(fmt.Sprintf("%-8s", kind.label)) + level(used, used+free, share(used, used+free, 30, heat(used, used+free))) + "  " + text + "\n")
		}
	}
	b.WriteString("\n" + dim("This is the whole file system, shared with everybody. FS_PATHS sets which ones are shown."))
	return b.String(), nil
}

// keyHelp explains the keys, in two columns if there is room.
func keyHelp(width int) string {
	left, right := strings.Split(helpKeys, "\n"), strings.Split(helpMore, "\n")
	const column = 62
	var out []string
	if width < 2*column {
		out = append(append(left, ""), right...)
	} else {
		for i := range max(len(left), len(right)) {
			a, b := "", ""
			if i < len(left) {
				a = left[i]
			}
			if i < len(right) {
				b = right[i]
			}
			out = append(out, fmt.Sprintf("%-*s%s", column, a, b))
		}
	}
	for i, l := range out {
		for _, title := range helpTitles {
			l = strings.Replace(l, title, cyan(title), 1)
		}
		out[i] = l
	}
	return strings.Join(out, "\n")
}

var helpTitles = []string{"MOVE", "JOB", "ELSEWHERE", "RIGHT SIDE", "LOG", "MOUSE", "WHAT THE NUMBERS MEAN"}

const helpKeys = `MOVE
  up/down, j k   move, also to the titles
  g G            first, last
  tab            next section
  space          fold a section, it stays folded
  left, right    on a title: close or open it
  /              show only some jobs

JOB
  enter          tasks of an array, or the log
  l              log
  y              why it waits or failed
  u              CPU and memory used, what to change
  i              memory and disk use now
  x              cancel
  R              run the failed tasks again
  s              in an array: slowest first

ELSEWHERE
  n              build a new job
  f              nodes and partitions
  S              shell on a compute node
  p r            pause, refresh now
  q              quit`

const helpMore = `RIGHT SIDE (windows from 150 columns)
  J K            scroll it
  < > =          resize, normal size
  on a title     statistics, such as common errors

LOG
  up/down, G     scroll, follow the end
  / n N          search, older, newer match
  e              error before this one
  [ ]            log of the job above, below
  w c o          wrap lines, copy path, open in less

MOUSE
  click          select; again to open; titles fold
  top bar        jump to a section, nodes or disk
  last line      press that key
  drag in a log  select text and copy it
  log at right   open it in full
  middle line    drag to resize
  right click    back
  m              mouse off, to select anything

WHAT THE NUMBERS MEAN
  TASKS          done of all; for failed jobs, failed of all
  MEM            most used / asked; red from 90 %
  CPU            cores busy on average / asked for
  ~4:10          median time of the tasks`
