package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// target names what the panel shows: a job or task ID, or the title of a
// section, a node, a partition or a script behind a word.
func (m *tui) target() string {
	switch m.screen {
	case screenForm:
		return "script " + m.form.from.path()
	case screenPick:
		var i int
		if n, _ := fmt.Sscan(m.selected().id, &i); n == 1 && i < len(m.templates) {
			return "script " + m.templates[i].path()
		}
		return ""
	case screenJobs:
		r := m.selected()
		if section := strings.TrimLeft(r.key, "#+"); r.id == "" && section != "" {
			return "section " + section
		}
		return r.id
	case screenTasks:
		if r := m.selected(); r.id != "" || r.key == "" {
			return r.id
		}
		return "array " + m.array
	}
	return m.selected().id
}

func (t template) path() string {
	if filepath.IsAbs(t.script) {
		return t.script
	}
	return filepath.Join(t.dir, t.script)
}

// side fills the panel. Text that does not fit can be scrolled: the log from
// its end, everything else from its start.
func (m *tui) side(width, height int) []string {
	m.logRow = -1
	target := m.target()
	kind, name, _ := strings.Cut(target, " ")
	var out []string
	switch kind {
	case "":
		return nil
	case "section":
		out = m.sectionPanel(name, width)
	case "array":
		out = m.extremes(width)
	case "part":
		if m.cluster != nil {
			out = m.cluster.partitionPanel(name, width)
		}
	case "node", "script":
		p, loaded := m.peeks[target]
		out = append(out, yellow(name))
		if !loaded {
			out = append(out, "", dim("loading..."))
		}
		for _, l := range p.log {
			out = append(out, ansi.Truncate(l, width, "…"))
		}
	default:
		return m.panel(target, width, height)
	}
	m.sideLog = false
	m.sideAt = max(0, min(m.sideAt, len(out)-height))
	return out[m.sideAt:min(len(out), m.sideAt+height)]
}

// scrollSide moves the text of the panel by some lines, down if positive.
func (m *tui) scrollSide(lines int) {
	if m.sideLog {
		lines = -lines // counted from the end
	}
	m.sideAt = max(0, m.sideAt+lines)
}

// loadText reads a node or a script for the panel.
func (m *tui) loadText(target string) tea.Cmd {
	kind, name, _ := strings.Cut(target, " ")
	old, known := m.peeks[target]
	if m.peeking || known && (kind == "script" || time.Since(old.at) < slowEvery) {
		return nil
	}
	m.peeking = true
	return func() tea.Msg {
		p := peek{at: time.Now()}
		if kind == "node" {
			text, err := nodeOutput(name)
			if err != nil {
				text = red(err.Error())
			}
			p.log = strings.Split(strings.TrimRight(text, "\n"), "\n")
			return peekMsg{target, p}
		}
		f, err := os.Open(name)
		if err != nil {
			p.log = []string{red(err.Error())}
			return peekMsg{target, p}
		}
		defer f.Close()
		head, _ := io.ReadAll(io.LimitReader(f, 32<<10))
		p.log = []string{""}
		for _, l := range strings.Split(strings.TrimRight(string(head), "\n"), "\n") {
			l = plainLine(l)
			switch {
			case strings.HasPrefix(l, "#SBATCH"):
				l = cyan(l)
			case strings.HasPrefix(strings.TrimSpace(l), "#"):
				l = dim(l)
			}
			p.log = append(p.log, l)
		}
		return peekMsg{target, p}
	}
}

// sectionPanel sums up one section of the job list.
func (m *tui) sectionPanel(section string, width int) []string {
	s := m.snap
	var out []string
	add := func(label, value string) { out = append(out, dim(fmt.Sprintf("%-10s", label))+value) }
	title := func(text string) { out = append(out, "", cyan(text)) }
	const wide = 20
	switch section {
	case "RUNNING":
		out = append(out, yellow("ALL RUNNING JOBS"))
		var rss int64
		var busy float64
		sampled := 0
		parts := map[string]int{}
		for _, g := range s.groups {
			if g.Run > 0 {
				parts[g.Part] += g.Run
			}
			for _, t := range g.Tasks {
				if u, ok := s.usage[t.Raw]; ok {
					rss += u.RSS
					busy += u.Cores
					sampled++
				}
			}
		}
		add("tasks", fmt.Sprint(s.runN))
		if sampled > 0 {
			add("cpu", share(int64(busy*100), int64(s.cpus)*100, wide, cyan)+fmt.Sprintf("  %.1f of %s busy on average", busy, plural(s.cpus, "reserved CPU")))
			add("memory", memText(rss, s.runMem, wide))
		}
		title("TASKS BY PARTITION")
		out = append(out, countLines(parts, width)...)
	case "QUEUED":
		out = append(out, yellow("ALL WAITING JOBS"))
		add("tasks", fmt.Sprint(s.pendN))
		why := map[string]int{}
		for _, g := range s.groups {
			if g.Pend > 0 {
				why[g.waits()] += g.Pend
			}
		}
		title("WHAT THEY WAIT FOR")
		out = append(out, countLines(why, width)...)
	case "FAILED":
		out = append(out, m.failStats(width)...)
	case "DONE":
		out = append(out, yellow("DONE IN THE LAST 24 HOURS"))
		type kind struct {
			name        string
			tasks       int
			secs, peak  int64
			req, cpuSec int64
		}
		byName := map[string]*kind{}
		var kinds []*kind
		var total int64
		for _, e := range s.acct {
			if e.State != "COMPLETED" {
				continue
			}
			k := byName[e.Name]
			if k == nil {
				k = &kind{name: e.Name}
				byName[e.Name] = k
				kinds = append(kinds, k)
			}
			k.tasks++
			k.secs += elapsedSec(e.Elapsed)
			k.cpuSec += e.cpuSec()
			total += e.cpuSec()
			if e.RSS > k.peak {
				k.peak, k.req = e.RSS, memKib(e.reqMem())
			}
		}
		add("tasks", fmt.Sprint(s.doneN))
		add("cpu time", fmt.Sprintf("%.1f CPU hours reserved", float64(total)/3600))
		title("BY JOB NAME")
		out = append(out, dim(fmt.Sprintf("%-24s %6s %10s %10s  %s", "NAME", "TASKS", "CPU HOURS", "MEAN TIME", "MOST MEMORY USED/ASKED")))
		slices.SortStableFunc(kinds, func(a, b *kind) int { return cmp.Compare(b.cpuSec, a.cpuSec) })
		for _, k := range kinds {
			mem := ""
			if k.peak > 0 {
				mem = memField(k.peak, fmt.Sprintf("%dK", k.req), 11) + " " + usedShare(k.peak, k.req)
			}
			out = append(out, ansi.Truncate(fmt.Sprintf("%-24s %6d %10.1f %10s  %s", ansi.Truncate(k.name, 24, "…"), k.tasks,
				float64(k.cpuSec)/3600, fmtSec(k.secs/int64(k.tasks)), mem), width, "…"))
		}
		out = append(out, "", dim("The reserved CPU time counts, used or not. slurm eff shows what was idle."))
	}
	return out
}

// cpuSec is the CPU time that a task reserved.
func (e acctEntry) cpuSec() int64 {
	cpus, _ := strconv.ParseInt(e.Cpus, 10, 64)
	return elapsedSec(e.Elapsed) * max(1, cpus)
}

// failStats counts which errors stopped the most tasks.
func (m *tui) failStats(width int) []string {
	s := m.snap
	causes, jobs, tasks := failCauses(s, listOpts{reasons: m.reasons})
	out := []string{yellow("FAILED IN THE LAST 24 HOURS")}
	if tasks == 0 {
		return out
	}
	add := func(label, value string) { out = append(out, dim(fmt.Sprintf("%-10s", label))+value) }
	var lost int64
	for _, e := range s.fails {
		lost += e.cpuSec()
	}
	ended := int64(s.doneN + len(s.fails))
	add("failed", fmt.Sprintf("%s of %s", plural(tasks, "task"), plural(jobs, "job")))
	add("rate", share(int64(tasks), ended, 20, red)+fmt.Sprintf("  of the %d tasks that ran to an end", ended))
	add("lost", fmt.Sprintf("%.1f CPU hours", float64(lost)/3600))
	out = append(out, "", cyan("MOST COMMON ERRORS"))
	slices.SortStableFunc(causes, func(a, b *failCause) int { return cmp.Compare(b.tasks, a.tasks) })
	for _, c := range causes {
		var names []string
		for _, j := range c.jobs {
			if !slices.Contains(names, j.last.Name) {
				names = append(names, j.last.Name)
			}
		}
		out = append(out, share(int64(c.tasks), int64(tasks), 20, red)+fmt.Sprintf("  %s in %s", plural(c.tasks, "task"), plural(len(c.jobs), "job")))
		lines := strings.Split(ansi.Wrap(c.reason, max(10, width-2), ""), "\n")
		for _, l := range lines[:min(len(lines), 3)] {
			out = append(out, "  "+red(l))
		}
		out = append(out, "  "+dim(ansi.Truncate(strings.Join(names, ", "), width-2, "…")), "")
	}
	return append(out, dim("An array counts under the error of the task that failed last."))
}

// countLines lists what occurs most often first.
func countLines(count map[string]int, width int) []string {
	keys := make([]string, 0, len(count))
	for k := range count {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Or(cmp.Compare(count[b], count[a]), cmp.Compare(a, b)) })
	var out []string
	for _, k := range keys {
		out = append(out, ansi.Truncate(fmt.Sprintf("%6d  %s", count[k], k), width, "…"))
	}
	return out
}

// share is a bar with its percentage, so that it needs no key.
func share(part, whole int64, width int, paint func(string) string) string {
	return bar(part, whole, width, paint) + " " + usedShare(part, whole)
}

func usedShare(part, whole int64) string {
	if whole <= 0 {
		return "   ?"
	}
	return fmt.Sprintf("%3d%%", (part*100+whole/2)/whole)
}

// saved is what the live view remembers from one start to the next.
type saved struct {
	Folded map[string]bool `json:"folded,omitempty"`
	Split  int             `json:"split,omitempty"` // width of the list in percent
}

func savedPath() string {
	return filepath.Join(filepath.Dir(filepath.Dir(submissionPath("x"))), "view.json")
}

// remember is a convenience: a view that cannot be saved is no error.
func (m *tui) remember() {
	data, err := json.Marshal(saved{m.folded, m.split})
	if err == nil && os.MkdirAll(filepath.Dir(savedPath()), 0o700) == nil {
		os.WriteFile(savedPath(), data, 0o600)
	}
}

func (m *tui) recall() {
	var v saved
	data, err := os.ReadFile(savedPath())
	if err != nil || json.Unmarshal(data, &v) != nil {
		return
	}
	m.split = v.Split
	if v.Folded != nil {
		m.folded = v.Folded
	}
}
