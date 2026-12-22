package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// The fields of a form by their place in it, and submitAt for the button.
const (
	fieldArray = iota
	fieldMem
	fieldTime
	fieldCPUs
	fieldPart
	fieldName
	fieldArgs
	submitAt
)

// formOrder is how the fields stand on the screen: first what to ask for.
var formOrder = []int{fieldMem, fieldTime, fieldCPUs, fieldPart, fieldArray, fieldName, fieldArgs, submitAt}

type formLine struct {
	text  string
	field int // -1 for none
}

// choice is one value of a field and how the form shows it.
type choice struct{ value, label string }

func (x *field) shown(v string) string {
	if x.long == "time" {
		if sec, ok := limitSec(v); ok && sec > 0 {
			return longTime(sec)
		}
	}
	if x.long == "mem" && allDigits(v) {
		return shortMem(memKib(v + "M"))
	}
	return v
}

// choices are the usual values, with the current one in its place.
func (x *field) choices(now string, c *cluster) []choice {
	var list []choice
	if x.long == "partition" {
		if c == nil {
			return nil
		}
		for _, p := range c.parts {
			list = append(list, choice{p.name, p.name})
		}
		return list
	}
	for _, v := range usual[x.long] {
		list = append(list, choice{v, x.shown(v)})
	}
	if now != "" && x.size(now) > 0 && !slices.ContainsFunc(list, func(o choice) bool { return x.size(o.value) == x.size(now) }) {
		at := slices.IndexFunc(list, func(o choice) bool { return x.size(o.value) > x.size(now) })
		if at < 0 {
			at = len(list)
		}
		list = slices.Insert(list, at, choice{now, x.shown(now)})
	}
	return list
}

// pickers draws the choices around the current one, as many as fit.
func (f *form) pickers(i int, c *cluster, width int) string {
	x := &f.fields[i]
	now := f.setting(x.long)
	byDefault := false
	if p := (*partition)(nil); i == fieldPart && now == "" && c != nil {
		if p = f.partition(c); p != nil {
			now, byDefault = p.name, true
		}
	}
	list := x.choices(now, c)
	cur := slices.IndexFunc(list, func(o choice) bool {
		return o.value == now || i != fieldPart && now != "" && x.size(o.value) == x.size(now)
	})
	if cur < 0 && now != "" { // unknown, or still being typed
		return color("\x1b[33;7m", " "+now+" ")
	}
	from, to := max(0, cur), max(0, cur)
	used := 0
	if len(list) > 0 {
		used = len(list[from].label) + 2
	}
	for grown := true; grown && len(list) > 0; {
		grown = false
		if to+1 < len(list) && used+len(list[to+1].label)+2 <= width-4 {
			to++
			used += len(list[to].label) + 2
			grown = true
		}
		if from > 0 && used+len(list[from-1].label)+2 <= width-4 {
			from--
			used += len(list[from].label) + 2
			grown = true
		}
	}
	var b strings.Builder
	if from > 0 {
		b.WriteString(dim("‹ "))
	}
	for k := from; k <= to && k < len(list); k++ {
		text := " " + list[k].label + " "
		switch {
		case k != cur:
			text = dim(text)
		case x.value != "":
			text = color("\x1b[33;7m", text) // chosen here
		default:
			text = color("\x1b[7m", text)
		}
		b.WriteString(text)
	}
	if to < len(list)-1 {
		b.WriteString(dim(" ›"))
	}
	if cur < 0 {
		b.WriteString(dim("  the cluster decides"))
	} else if byDefault {
		b.WriteString(dim("  default"))
	}
	return b.String()
}

// view draws the form.
func (m *tui) formView(width int) []formLine {
	f := m.form
	var lines []formLine
	add := func(field int, text string) { lines = append(lines, formLine{text, field}) }
	title := func(text string) {
		if len(lines) > 0 && m.height >= 30 {
			add(-1, "")
		}
		add(-1, "  "+cyan(text))
	}
	put := func(i int) {
		x := &f.fields[i]
		mark, label := "  ", dim(fmt.Sprintf("%-11s", x.label))
		if f.at == i {
			mark, label = yellow("> "), bold(fmt.Sprintf("%-11s", x.label))
		}
		if usual[x.long] != nil || i == fieldPart && m.cluster != nil {
			add(i, mark+label+f.pickers(i, m.cluster, width-13))
			return
		}
		text, note := x.value, x.hint
		if i == fieldPart {
			note = "the default one"
		}
		if text == "" && x.fromScript != "" {
			text, note = x.fromScript, ""
		}
		if f.at == i {
			text = x.value + yellow("▏")
			if x.fromScript != "" {
				note = "in the script: " + x.fromScript
			}
		} else if x.value != "" {
			text, note = yellow(text), ""
		}
		if i == fieldArray && f.setting("array") != "" {
			note = plural(max(1, parseRangeSize(strings.SplitN(f.setting("array"), "%", 2)[0])), "task")
		}
		if text != "" {
			text += "  "
		}
		add(i, mark+label+" "+text+dim(note))
	}
	title("ASK FOR")
	put(fieldMem)
	put(fieldTime)
	put(fieldCPUs)
	put(fieldPart)
	if text := f.total(); text != "" {
		add(-1, "  "+dim(fmt.Sprintf("%-11s", "Together"))+" "+text)
	}
	if last := m.lastRuns(); last.tasks > 0 {
		add(-1, "")
		text := fmt.Sprintf("%s used at most %s and took at most %s", plural(last.tasks, "task"), shortMem(last.rss), fmtSec(last.sec))
		add(-1, "  "+dim(fmt.Sprintf("%-11s", "Last 24 h"))+" "+text)
		add(-1, "  "+strings.Repeat(" ", 12)+hints("ctrl+l", fmt.Sprintf("ask for %s and %s", last.mem(), longTime(last.limit()))))
	}
	title("RUN")
	put(fieldArray)
	put(fieldName)
	put(fieldArgs)
	from := "this shell"
	if f.from.old != nil {
		from = "as saved with " + f.from.old.ID
	}
	add(-1, "  "+dim(fmt.Sprintf("%-11s", "Folder"))+" "+f.from.dir)
	add(-1, "  "+dim(fmt.Sprintf("%-11s", "Variables"))+" "+from)

	title("CAN IT RUN?")
	wrap := func(paint func(string) string, sign, text string) {
		for i, l := range strings.Split(ansi.Wrap(text, max(10, width-4), ""), "\n") {
			if i > 0 {
				sign = " "
			}
			add(-1, "  "+paint(sign+" "+l))
		}
	}
	args, err := f.args()
	switch {
	case err != nil:
		wrap(red, "✗", err.Error())
	case m.cluster == nil && m.clusterErr != nil:
		wrap(yellow, "?", "the limits could not be read: "+m.clusterErr.Error())
	case m.cluster == nil:
		add(-1, "  "+dim("asking Slurm for the limits..."))
	default:
		info, problems, notes := f.rules(m.cluster)
		for _, p := range problems {
			wrap(red, "✗", p)
		}
		for _, n := range notes {
			wrap(yellow, "!", n)
		}
		if len(problems)+len(notes) == 0 {
			wrap(green, "✓", "yes, it is within all limits")
		} else if p := f.better(m.cluster); p != nil {
			add(-1, "    "+hints("ctrl+f", "fix it: take "+p.name))
		}
		if info != "" {
			wrap(dim, " ", info)
		}
	}
	if err == nil {
		title("COMMAND")
		for _, l := range strings.Split(ansi.Wrap(commandLine(args), max(10, width-4), " "), "\n") {
			add(-1, "  "+l)
		}
	}
	add(-1, "")
	mark, text := "  ", color("\x1b[32;7m", "  Submit  ")
	if f.at == submitAt {
		mark, text = yellow("> "), color("\x1b[1;32;7m", "  Submit  ")+dim("  enter")
	}
	add(submitAt, mark+text)
	return lines
}

// total is what all tasks that run at the same time ask for.
func (f *form) total() string {
	array := f.setting("array")
	if array == "" {
		return ""
	}
	spec, limit, _ := strings.Cut(array, "%")
	tasks := max(1, parseRangeSize(spec))
	if n, err := strconv.Atoi(limit); err == nil && n > 0 {
		tasks = min(tasks, n)
	}
	cpus, _ := strconv.Atoi(f.setting("cpus-per-task"))
	text := fmt.Sprintf("%s at once: %s", plural(tasks, "task"), plural(tasks*max(1, cpus), "CPU"))
	mem := f.fields[fieldMem]
	if kib := mem.size(f.setting("mem")); kib > 0 {
		text += ", " + shortMem(kib*int64(tasks)) + " memory"
	}
	return text
}

// better finds the partition with the highest priority that takes the job as
// it is. Those with limits per person are for other uses, so they come last.
func (f *form) better(c *cluster) *partition {
	x := &f.fields[fieldPart]
	old := x.value
	defer func() { x.value = old }()
	now := f.partition(c)
	if now == nil { // a name that does not exist
		x.value = ""
		now = f.partition(c)
	}
	var best *partition
	for _, p := range c.parts {
		if a, b := now.arch(), p.arch(); a != b && a != "" && b != "" {
			continue // the programs of the job would not run there
		}
		x.value = p.name
		if _, problems, notes := f.rules(c); len(problems)+len(notes) > 0 {
			continue
		}
		if best == nil {
			best = p
			continue
		}
		a, _ := strconv.Atoi(p.prio)
		b, _ := strconv.Atoi(best.prio)
		if free, had := p.perPerson() == "", best.perPerson() == ""; free && !had || free == had && a > b {
			best = p
		}
	}
	return best
}

// arch is the processor type of the nodes, empty if unknown or mixed.
func (p *partition) arch() string {
	if p == nil || len(p.nodes) == 0 {
		return ""
	}
	for _, n := range p.nodes {
		if n.arch != p.nodes[0].arch {
			return ""
		}
	}
	return p.nodes[0].arch
}

// runs is what the finished tasks of the same name needed.
type runs struct {
	tasks    int
	rss, sec int64
}

func (r runs) mem() string {
	const gib = 1 << 20
	return fmt.Sprintf("%dG", max(1, (r.rss*5/4+gib-1)/gib)) // a quarter to spare
}

func (r runs) limit() int64 {
	sec, _ := limitSec(limitFor(r.sec))
	return sec
}

func (m *tui) lastRuns() (r runs) {
	if m.snap == nil {
		return
	}
	name := m.form.setting("job-name")
	if name == "" {
		name = filepath.Base(m.form.from.script)
	}
	for _, e := range m.snap.acct {
		if e.State == "COMPLETED" && e.Name == name && e.RSS > 0 {
			r.tasks++
			r.rss, r.sec = max(r.rss, e.RSS), max(r.sec, elapsedSec(e.Elapsed))
		}
	}
	return
}

func (m *tui) keyForm(k string) tea.Cmd {
	f := m.form
	move := func(step int) {
		at := slices.Index(formOrder, f.at) + step
		f.at = formOrder[min(max(0, at), len(formOrder)-1)]
		if f.at != submitAt {
			f.fields[f.at].fresh = true
		}
	}
	switch k {
	case "esc":
		m.screen = screenPick
		return nil
	case "up", "shift+tab":
		move(-1)
		return nil
	case "down", "tab":
		move(1)
		return nil
	case "enter", "ctrl+s":
		if k == "enter" && f.at != submitAt {
			move(1)
			return nil
		}
		args, err := f.args()
		if err != nil {
			m.notice = red(err.Error())
			return nil
		}
		dir, env := f.from.dir, f.environ()
		text := "Submit " + f.from.script + "?"
		if m.cluster != nil {
			if _, problems, _ := f.rules(m.cluster); len(problems) > 0 {
				text = red("It cannot run like this: "+problems[0]+".") + " Submit " + f.from.script + " anyway?"
			}
		}
		m.ask = &question{text, func() tea.Msg {
			id, err := submitAndSave(dir, args, env)
			return submittedMsg{id, err}
		}}
		return nil
	case "ctrl+f":
		if m.cluster != nil {
			if p := f.better(m.cluster); p != nil {
				f.fields[fieldPart].value = p.name
			} else {
				m.notice = "no partition takes this job as it is"
			}
		}
		return nil
	case "ctrl+l":
		if last := m.lastRuns(); last.tasks > 0 {
			f.fields[fieldMem].value, f.fields[fieldTime].value = last.mem(), limitFor(last.sec)
		}
		return nil
	}
	if f.at == submitAt {
		return nil
	}
	x := &f.fields[f.at]
	switch k {
	case "left", "right":
		if f.at == fieldPart && m.cluster != nil {
			step := 1
			if k == "left" {
				step = -1
			}
			x.value = f.nextPartition(m.cluster, step)
			return nil
		}
		x.step(k == "right")
	case "ctrl+u":
		x.value = ""
	default:
		if picks := usual[x.long] != nil || f.at == fieldPart; picks && x.fresh && len([]rune(k)) == 1 {
			x.value = "" // typing starts a new value instead of adding to the old one
		}
		x.value = editText(x.value, k)
		x.fresh = false
		return nil
	}
	x.fresh = true
	return nil
}

// clickForm chooses the value, field or button under the pointer.
func (m *tui) clickForm(line int, word string) tea.Cmd {
	if k, _, _ := strings.Cut(word, " "); strings.HasPrefix(k, "ctrl+") {
		return m.key(k)
	}
	lines := m.formView(m.rowWidth())
	line += m.formTop
	if line < 0 || line >= len(lines) || lines[line].field < 0 {
		return nil
	}
	f := m.form
	f.at = lines[line].field
	if f.at == submitAt {
		if word == "Submit" {
			return m.key("enter")
		}
		return nil
	}
	x := &f.fields[f.at]
	x.fresh = true
	for _, o := range x.choices(f.setting(x.long), m.cluster) {
		if o.label == word {
			x.value = o.value
		}
	}
	return nil
}
