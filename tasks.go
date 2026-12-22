package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// A task's subject: a BIDS label, else a bare code such as ml160216.
var (
	bidsRe    = regexp.MustCompile(`\bsub-([A-Za-z0-9]+)`)
	subjectRe = regexp.MustCompile(`\b[a-z]{2}[0-9]{6}\b`)
)

func subjectOf(text string) string {
	if m := bidsRe.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return subjectRe.FindString(text)
}

// loadSubjects reads the subject of each task from the start of its log.
func loadSubjects(tasks, history []acctEntry) map[string]string {
	find := logFinder(history)
	res := map[string]string{}
	for _, e := range tasks {
		res[e.ID] = ""
		f, err := os.Open(find(e))
		if err != nil {
			continue
		}
		head, _ := io.ReadAll(io.LimitReader(f, 16<<10))
		f.Close()
		res[e.ID] = subjectOf(string(head))
	}
	return res
}

type taskOpts struct {
	slowest  bool // sort by time instead of by state
	reasons  map[string]string
	subjects map[string]string
	width    int  // of the list, 0 to leave long errors on one line
	short    bool // cut long errors, the panel shows them
	folded   map[string]bool
}

type taskItem struct {
	acctEntry
	num, rank int
	secs      int64
	live      *task
}

// arrayTasks merges history and queue into one list of an array's tasks.
func arrayTasks(s *snapshot, key string) (items []taskItem, g *jobGroup) {
	live := map[string]*task{}
	for _, other := range s.groups {
		if other.Key == key {
			g = other
			for i := range g.Tasks {
				live[g.Tasks[i].ID] = &g.Tasks[i]
			}
		}
	}
	add := func(e acctEntry, t *task) {
		it := taskItem{acctEntry: e, live: t, secs: elapsedSec(e.Elapsed), rank: 3}
		_, sub, _ := strings.Cut(e.ID, "_")
		fmt.Sscanf(strings.TrimPrefix(sub, "["), "%d", &it.num)
		switch {
		case isFailState(e.State):
			it.rank = 0
		case e.State == "RUNNING":
			it.rank = 1
		case e.State == "PENDING":
			it.rank = 2
		}
		items = append(items, it)
	}
	for _, e := range s.arrays[key] {
		if t := live[e.ID]; t != nil {
			e.State, e.Elapsed = "RUNNING", t.Elapsed
			delete(live, e.ID)
			add(e, t)
			continue
		}
		add(e, nil)
	}
	for id, t := range live {
		add(acctEntry{ID: id, Raw: t.Raw, State: "RUNNING", Elapsed: t.Elapsed}, t)
	}
	return items, g
}

// columns are the same for all tasks. The ID of the array is in the title of
// the screen, so a task only shows its number.
func (o taskOpts) columns(num, subject, state, took, mem, at, rest string) string {
	if o.slowest {
		subject = fmt.Sprintf("%-12s %-10s", trunc(subject, 12), state)
	}
	return strings.TrimRight(fmt.Sprintf("%-8s %-12s %9s  %s%s  %s%s  %s", trunc(num, 8), trunc(subject, 24), took,
		mem, strings.Repeat(" ", max(0, 16-ansi.StringWidth(mem))), at, strings.Repeat(" ", max(0, 9-ansi.StringWidth(at))), rest), " ")
}

// taskRows lists the tasks of one array by state, or the slowest first.
func taskRows(s *snapshot, key string, o taskOpts) []row {
	items, g := arrayTasks(s, key)
	if len(items) == 0 {
		return []row{{text: dim("loading...")}}
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if o.slowest && a.secs != b.secs {
			return a.secs > b.secs
		}
		if !o.slowest && a.rank != b.rank {
			return a.rank < b.rank
		}
		return a.num < b.num
	})
	median := medianTime(items)
	count := map[int]int{}
	for _, it := range items {
		n := 1
		if _, spec, ok := strings.Cut(it.ID, "_["); ok {
			n = max(1, parseRangeSize(strings.SplitN(strings.TrimSuffix(spec, "]"), "%", 2)[0]))
		}
		count[it.rank] += n
	}
	names := []string{"FAILED", "RUNNING", "WAITING", "DONE"}
	last := [][2]string{{"ENDED", "ERROR"}, {"CPU", "NODE"}, {"", "WAITING FOR"}, {"ENDED", ""}}
	var rows []row
	section, above := "", ""
	for _, it := range items {
		title, heads := fmt.Sprintf("%s (%d)", names[it.rank], count[it.rank]), last[it.rank]
		name := names[it.rank]
		if o.slowest {
			name, title, heads = "ALL", "ALL TASKS, SLOWEST FIRST", [2]string{"ENDED", ""}
		}
		if name != section {
			if section != "" {
				rows = append(rows, row{})
			}
			section = name
			mark := "▾ "
			if o.folded[name] {
				mark = "▸ "
			}
			rows = append(rows, row{key: "#" + name, text: cyan(mark + title)})
			if !o.folded[name] {
				rows = append(rows, row{text: dim(o.columns("TASK", "SUBJECT", "STATE", "TIME", "MEM USED/ASKED", heads[0], heads[1]))})
			}
		}
		if o.folded[name] {
			continue
		}
		_, num, _ := strings.Cut(it.ID, "_")
		num = strings.Trim(num, "[]")
		subject := o.subjects[it.ID]
		if subject == "" {
			subject = "-"
		}
		state := strings.ToLower(it.State)
		took := fmtSec(it.secs)
		mem, at, rest := "", endTime(it.End), ""
		if it.RSS > 0 {
			mem = memField(it.RSS, it.reqMem(), 11) + " " + usedShare(it.RSS, memKib(it.reqMem()))
		}
		var more []row
		switch {
		case it.rank == 0:
			if text := shortReason(it.acctEntry, o.reasons); text == above {
				rest = dim("same error")
			} else {
				above = text
				if o.short {
					rest = red(text)
				} else {
					var head string
					before := strings.Repeat(" ", ansi.StringWidth(o.columns("", "", "", "", "", "", "x"))-1)
					head, more = wrapReason(before, text, 0, o.width)
					rest = strings.TrimPrefix(head, before)
				}
			}
		case it.live != nil && g != nil:
			u, ok := s.usage[it.live.Raw]
			mem = memField(u.RSS, g.Mem, 11) + " " + level(u.RSS, memKib(g.Mem), usedShare(u.RSS, memKib(g.Mem)))
			at, rest = strings.TrimSpace(ansi.Strip(cpuField(u, ok, g.Cpus))), shortNode(it.live.Node)
			if left := leftSec(it.live.Left); left < 1<<62 && it.secs+left > 0 && it.secs*100/(it.secs+left) >= 75 {
				rest += "  " + level(it.secs, it.secs+left, it.live.Left+" until the time limit")
			}
			if o.slowest {
				at = ""
			}
		case it.rank == 2:
			took, at, subject = "", "", ""
			if g != nil {
				rest = g.waits()
			}
		default:
			if it.State != "COMPLETED" {
				rest = yellow(state)
			} else if median > 0 && it.secs*2 >= median*3 {
				rest = yellow(fmt.Sprintf("%.1f times the median", float64(it.secs)/float64(median)))
			}
		}
		rows = append(rows, row{key: it.ID, id: it.ID, text: o.columns(num, subject, trunc(state, 10), took, mem, at, rest)})
		rows = append(rows, more...)
	}
	return rows
}

// taskName is short where the array is named already.
func taskName(id string) string {
	_, num, _ := strings.Cut(id, "_")
	return "task " + num
}

// medianTime of the tasks that completed, 0 before there are three.
func medianTime(items []taskItem) int64 {
	var secs []int64
	for _, it := range items {
		if it.State == "COMPLETED" {
			secs = append(secs, it.secs)
		}
	}
	if len(secs) < 3 {
		return 0
	}
	return median(secs)
}

// taskSummary compares the times of the successful tasks and estimates when
// the rest will be done, assuming they take the median time.
func taskSummary(s *snapshot, key string, subjects map[string]string) string {
	items, g := arrayTasks(s, key)
	var done []taskItem
	for _, it := range items {
		if it.State == "COMPLETED" {
			done = append(done, it)
		}
	}
	if len(done) == 0 {
		return ""
	}
	slices.SortFunc(done, func(a, b taskItem) int { return int(a.secs - b.secs) })
	name := func(it taskItem) string {
		who := subjects[it.ID]
		if who == "" {
			who = taskName(it.ID)
		}
		return fmtSec(it.secs) + " (" + who + ")"
	}
	median := done[len(done)/2].secs
	out := fmt.Sprintf("%d done", len(done))
	if len(done) > 1 {
		out += fmt.Sprintf(" · median %s · fastest %s · slowest %s", fmtSec(median), name(done[0]), name(done[len(done)-1]))
	}
	if g != nil && g.Run > 0 && len(done) >= 3 {
		work := int64(g.Pend) * median
		longest := int64(0)
		for _, t := range g.Tasks {
			rest := max(0, median-elapsedSec(t.Elapsed))
			work += rest
			longest = max(longest, rest)
		}
		if left := max(longest, work/int64(g.Run)); left > 0 {
			out += " · about " + fmtSec(left) + " to go"
		}
	}
	return out
}

func cmdTasks(id string) error {
	if id == "" {
		return errors.New("usage: slurm t <array id>")
	}
	key, _, _ := strings.Cut(id, "_")
	s := takeSnapshot(nil, key, false, true)
	items, _ := arrayTasks(s, key)
	if len(items) == 0 {
		return errors.New("no tasks found for " + key)
	}
	var started, failed []acctEntry
	for _, it := range items {
		if it.State != "PENDING" {
			started = append(started, it.acctEntry)
		}
		if needsLog(it.acctEntry) {
			failed = append(failed, it.acctEntry)
		}
	}
	history := append(append([]acctEntry{}, s.arrays[key]...), s.acct...)
	o := taskOpts{width: screenWidth(), slowest: true, subjects: loadSubjects(started, history), reasons: loadReasons(failed, history)}
	if line := taskSummary(s, key, o.subjects); line != "" {
		fmt.Println(line)
	}
	for _, r := range taskRows(s, key, o) {
		if r.key != "#ALL" {
			fmt.Println(r.text)
		}
	}
	return nil
}

// overview sums up the array on screen.
func (m *tui) overview(width int) []string {
	items, g := arrayTasks(m.snap, m.array)
	if len(items) == 0 {
		return nil
	}
	who := func(it taskItem) string { return cmp.Or(m.subjects[it.ID], taskName(it.ID)) }
	out := []string{cyan("OVERVIEW")}
	add := func(label, value string) {
		out = append(out, ansi.Truncate(dim(fmt.Sprintf("%-9s", label))+value, width, "…"))
	}
	const wide = 24
	done, failed, waiting := 0, 0, 0
	if g != nil {
		waiting = g.Pend
	}
	var low, high taskItem
	var cores float64
	req, running, sampled := int64(0), 0, 0
	nodes := map[string]int{}
	left := int64(1 << 62)
	for _, it := range items {
		rss := it.RSS
		switch {
		case it.State == "COMPLETED":
			done++
		case it.rank == 0:
			failed++
		case it.live != nil:
			running++
			nodes[it.live.Node]++
			left = min(left, leftSec(it.live.Left))
			if u, ok := m.snap.usage[it.live.Raw]; ok {
				rss = u.RSS
				cores += u.Cores
				sampled++
			}
		}
		if rss > 0 {
			it.RSS = rss
			if low.RSS == 0 || rss < low.RSS {
				low = it
			}
			if rss > high.RSS {
				high = it
			}
		}
		req = max(req, memKib(it.reqMem()))
	}
	all := done + failed + running + waiting
	text := share(int64(done), int64(all), wide, green) + fmt.Sprintf("  %d of %d", done, all)
	for _, x := range []struct {
		n     int
		word  string
		paint func(string) string
	}{{running, "running", green}, {waiting, "waiting", dim}, {failed, "failed", red}} {
		if x.n > 0 {
			text += ", " + x.paint(fmt.Sprintf("%d %s", x.n, x.word))
		}
	}
	add("done", text)
	if g != nil {
		req = max(req, memKib(g.Mem))
	}
	if high.RSS > 0 {
		add("memory", memText(high.RSS, req, wide)+dim(fmt.Sprintf("  most: %s, least: %s with %s", who(high), who(low), shortMem(low.RSS))))
	}
	if sampled > 0 && g != nil {
		cpus := max(1, g.Cpus) * sampled
		add("cpu", share(int64(cores*100), int64(cpus)*100, wide, cyan)+fmt.Sprintf("  %.1f of %s busy", cores, plural(cpus, "CPU")))
	}
	if left < 1<<62 {
		add("limit", fmtSec(left)+" until the first task hits its time limit")
	}
	if len(nodes) > 0 {
		names := slices.Sorted(maps.Keys(nodes))
		for i, n := range names {
			names[i] = fmt.Sprintf("%s: %d", shortNode(n), nodes[n])
		}
		add("nodes", strings.Join(names, "  "))
	}
	return out
}

// extremes names the tasks that stand out, for the title of a section.
func (m *tui) extremes(width int) []string {
	items, _ := arrayTasks(m.snap, m.array)
	for i := range items {
		if t := items[i].live; t != nil {
			items[i].RSS = m.snap.usage[t.Raw].RSS
		}
	}
	out := []string{yellow("TASKS THAT STAND OUT")}
	list := func(title string, value func(taskItem) int64, show func(int64) string) {
		sort.SliceStable(items, func(a, b int) bool { return value(items[a]) > value(items[b]) })
		out = append(out, "", cyan(title))
		for _, it := range items[:min(10, len(items))] {
			if v := value(it); v > 0 {
				out = append(out, ansi.Truncate(fmt.Sprintf("%-14s %-12s %s %8s", taskName(it.ID), trunc(m.subjects[it.ID], 12), bar(v, value(items[0]), 20, cyan), show(v)), width, "…"))
			}
		}
	}
	list("LONGEST", func(it taskItem) int64 { return it.secs }, fmtSec)
	list("MOST MEMORY", func(it taskItem) int64 { return it.RSS }, shortMem)
	return out
}
