package main

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

// row is one line of a list. Rows with a key can be selected, rows with an id
// stand for a job. One job can have a row in two sections, so keys differ.
type row struct {
	text, key, id string
	array         bool
	part          bool // goes on with the row above
}

type listOpts struct {
	limit   int  // failures to show, 0 for all
	live    bool // sections can be folded, and successful jobs are listed
	bars    bool
	folded  map[string]bool
	filter  string
	reasons map[string]string // error lines by job ID
	all     map[string]bool   // sections shown in full
	notes   map[string]string // what jobs are for, by job ID
	width   int               // of the screen, 0 to leave long errors on one line
}

func (o listOpts) match(id, name string) bool {
	f := strings.ToLower(o.filter)
	return strings.Contains(strings.ToLower(name), f) || strings.Contains(id, f)
}

// jobRows builds the job tables of the dashboard and the live view.
func jobRows(s *snapshot, o listOpts) []row {
	var rows []row
	add := func(section, title string, body []row) {
		if len(body) == 0 {
			return
		}
		if len(rows) > 0 {
			rows = append(rows, row{})
		}
		if !o.live {
			rows = append(append(rows, row{text: dim(title)}), body...)
			return
		}
		body = withNotes(body, o.notes, o.width)
		mark := "▾ "
		if o.folded[section] {
			mark, body = "▸ ", nil
		} else if o.filter == "" {
			body = shorten(section, body, o.all[section])
		}
		rows = append(append(rows, row{key: "#" + section, text: dim(mark + title)}), body...)
	}

	var running, queued []row
	for _, g := range s.groups {
		if !o.match(g.Key, g.Name) {
			continue
		}
		if g.Run > 0 {
			running = append(running, runningRow(g, o.bars))
		} else {
			queued = append(queued, queuedRow(g))
		}
	}
	if n := len(running); n > 0 {
		head := fmt.Sprintf("%-8s %-18s %-9s %10s %10s ", "JOBID", "NAME", "PARTITION", "ELAPSED", "LEFT")
		if o.bars {
			head += fmt.Sprintf("%-5s ", "TIME")
		}
		head += fmt.Sprintf(" %-11s ", "MEM")
		if o.bars {
			head += fmt.Sprintf("%-5s ", "")
		}
		head += fmt.Sprintf("%-7s %s", "CPU", "DETAIL")
		add("RUNNING", fmt.Sprintf("RUNNING (%d)", n), append([]row{{text: dim(head)}}, running...))
	}
	if n := len(queued); n > 0 {
		head := fmt.Sprintf("%-8s %-18s %-9s %8s  %s", "JOBID", "NAME", "PARTITION", "MEM", "WAITING")
		add("QUEUED", fmt.Sprintf("QUEUED (%d)", n), append([]row{{text: dim(head)}}, queued...))
	}

	failed, n, tasks := failedRows(s, o)
	if n > 0 {
		if o.limit > 0 && n > o.limit { // without reasons, every row is a job
			failed = append(failed[:o.limit], row{text: dim(fmt.Sprintf("... %d more: slurm f", n-o.limit))})
		}
		title := fmt.Sprintf("FAILED, LAST 24 H (%d)", n)
		if tasks > n {
			title = fmt.Sprintf("FAILED, LAST 24 H (%d jobs, %d tasks)", n, tasks)
		}
		add("FAILED", title, failed)
	}
	if o.live {
		done := doneRows(s, o)
		add("DONE", fmt.Sprintf("DONE, LAST 24 H (%d)", len(done)), done)
	}
	return rows
}

const firstJobs = 5

// shorten cuts a section after its first jobs and adds a row that shows the
// rest, or hides it again.
func shorten(section string, body []row, all bool) []row {
	jobs, end := 0, len(body)
	for i, r := range body {
		if jobs == firstJobs && !r.part {
			end = min(end, i)
		}
		if r.id != "" {
			jobs++
		}
	}
	if jobs <= firstJobs+1 { // the row for the rest would take as much room
		return body
	}
	if all {
		return append(slices.Clone(body), row{key: "+" + section, text: dim("- show less")})
	}
	return append(slices.Clone(body[:end]), row{key: "+" + section, text: yellow(fmt.Sprintf("+ %d more", jobs-firstJobs))})
}

func runningRow(g *jobGroup, bars bool) row {
	t := g.Tasks[0]
	for _, other := range g.Tasks[1:] {
		if leftSec(other.Left) < leftSec(t.Left) {
			t = other
		}
	}
	timeBar, memBar := "", ""
	if bars {
		spent, left := elapsedSec(t.Elapsed), leftSec(t.Left)
		timeBar = strings.Repeat(" ", 6)
		if left < 1<<62 && spent+left > 0 {
			timeBar = level(spent, spent+left, bar(spent, spent+left, 5)) + " "
		}
		memBar = level(g.Usage.RSS, memKib(g.Mem), bar(g.Usage.RSS, memKib(g.Mem), 5)) + " "
	}
	detail := t.Node
	if g.Total > 1 {
		detail = green(bar(int64(g.Done), int64(g.Total), 8)) + fmt.Sprintf(" %d/%d", g.Done, g.Total)
		if g.Failed > 0 {
			detail += " · " + red(fmt.Sprintf("%d failed", g.Failed))
		}
		detail += fmt.Sprintf(" · %d run", g.Run)
		if g.Pend > 0 {
			detail += fmt.Sprintf(" · %d wait", g.Pend)
		}
	}
	return row{key: "run " + g.Key, id: g.Key, array: g.isArray(), text: fmt.Sprintf("%-8s %-18s %-9s %10s %10s %s %s %s%s %s",
		g.Key, trunc(g.Name, 18), trunc(g.Part, 9), t.Elapsed, t.Left, timeBar,
		memField(g.Usage.RSS, g.Mem, 11), memBar, cpuField(g.Usage, g.Sampled > 0, g.Cpus), detail)}
}

func queuedRow(g *jobGroup) row {
	label := g.Name
	if g.Range != "" {
		label += "[" + g.Range + "]"
	}
	why := g.Reason
	if g.Dep != "" {
		why = "after " + strings.TrimSuffix(g.Dep, "_*")
		if strings.HasSuffix(g.Dep, "_*") {
			why += " (all tasks)"
		}
	}
	return row{key: "run " + g.Key, id: g.Key, array: g.isArray(), text: fmt.Sprintf("%-8s %-18s %-9s %8s  %s",
		g.Key, trunc(label, 18), trunc(g.Part, 9), g.Mem, why)}
}

// endedJob sums up the ended tasks of one job or array.
type endedJob struct {
	key          string
	array        bool
	last         acctEntry // the newest task with the wanted state
	count, total int
	peak         acctEntry // the task that used the most memory
	times        []int64
}

// endedJobs groups the tasks that satisfy want by job, newest first.
func endedJobs(rows []acctEntry, want func(acctEntry) bool) []*endedJob {
	var jobs []*endedJob
	byKey := map[string]*endedJob{}
	total := map[string]int{}
	for _, e := range rows {
		key, _, array := strings.Cut(e.ID, "_")
		if e.State != "RUNNING" && e.State != "PENDING" {
			total[key]++
		}
		if !want(e) {
			continue
		}
		j := byKey[key]
		if j == nil {
			j = &endedJob{key: key, array: array, last: e, peak: e}
			byKey[key] = j
			jobs = append(jobs, j)
		}
		j.count++
		if e.RSS > j.peak.RSS {
			j.peak = e
		}
		if e.State != "PENDING" {
			j.times = append(j.times, elapsedSec(e.Elapsed))
		}
		if e.End > j.last.End {
			j.last = e
		}
	}
	for _, j := range jobs {
		j.total = total[j.key]
		slices.Sort(j.times)
	}
	sort.SliceStable(jobs, func(a, b int) bool {
		x, y := jobs[a], jobs[b]
		return x.last.End > y.last.End || x.last.End == y.last.End && x.key > y.key
	})
	return jobs
}

// took is the time of a job, or the median of its tasks, marked with a ~.
func (j *endedJob) took() string {
	switch len(j.times) {
	case 0:
		return "-"
	case 1:
		return fmtSec(j.times[0])
	}
	return "~" + fmtSec(j.times[len(j.times)/2])
}

func (j *endedJob) tasks() string {
	switch {
	case !j.array:
		return ""
	case j.count < j.total:
		return fmt.Sprintf("%d of %d", j.count, j.total)
	case j.count == 1:
		return "1 task"
	}
	return fmt.Sprintf("%d tasks", j.count)
}

var numberRe = regexp.MustCompile(`[0-9]+(\.[0-9]+)?`)

// failedRows lists the failed jobs with one row per array, and counts the
// failed tasks behind them. Jobs that failed for the same reason stand
// together under it; numbers in the message may differ.
func failedRows(s *snapshot, o listOpts) (rows []row, jobs, tasks int) {
	type cause struct {
		reason string
		jobs   []*endedJob
		tasks  int
	}
	var causes []*cause
	byText := map[string]*cause{}
	for _, j := range endedJobs(s.acct, func(e acctEntry) bool { return isFailState(e.State) }) {
		if !o.match(j.key, j.last.Name) {
			continue
		}
		jobs++
		tasks += j.count
		text := shortReason(j.last, o.reasons)
		key := numberRe.ReplaceAllString(text, "N")
		if known := o.reasons[j.last.ID]; needsLog(j.last) && (known == "" || strings.HasSuffix(known, noLog)) {
			key = j.key // without a log the cause is open
		}
		c := byText[key]
		if c == nil {
			c = &cause{reason: text}
			byText[key] = c
			causes = append(causes, c)
		}
		c.jobs = append(c.jobs, j)
		c.tasks += j.count
	}
	for _, c := range causes {
		shared := len(c.jobs) > 1
		if shared {
			head := fmt.Sprintf("%d jobs, %d tasks  ", len(c.jobs), c.tasks)
			text, more := wrapReason(head, c.reason, 0, o.width)
			rows = append(append(rows, row{text: text}), more...)
		}
		for _, j := range c.jobs {
			text := fmt.Sprintf("  %-8s %-18s %-10s %-9s", j.key, trunc(j.last.Name, 18), j.tasks(), endTime(j.last.End))
			var more []row
			if shared {
				text = strings.TrimRight(text, " ")
			} else {
				text, more = wrapReason(text+"  ", c.reason, 0, o.width)
			}
			rows = append(append(rows, row{key: "fail " + j.key, id: j.key, array: j.array, text: text}), more...)
		}
	}
	return rows, jobs, tasks
}

// shortReason is reason with paths relative to the folder of the job.
func shortReason(e acctEntry, known map[string]string) string {
	text := reason(e, known)
	if len(e.WorkDir) > 1 {
		text = strings.ReplaceAll(text, e.WorkDir+"/", "")
	}
	return text
}

// wrapReason puts an error behind head and breaks it between words. The
// further lines start below the error. left is the space used before head.
func wrapReason(head, reason string, left, width int) (string, []row) {
	at := left + ansi.StringWidth(head)
	if width <= 0 || at+ansi.StringWidth(reason) <= width {
		return head + red(reason), nil
	}
	room := width - at
	if room < 24 { // too narrow for a column of its own
		return head + red(ansi.Truncate(reason, max(0, room), "…")), nil
	}
	lines := strings.Split(ansi.Wrap(reason, room, ""), "\n")
	var more []row
	for _, l := range lines[1:] {
		more = append(more, row{part: true, text: strings.Repeat(" ", at) + red(l)})
	}
	return head + red(lines[0]), more
}

// screenWidth is 0 when the output goes to a file or another program.
func screenWidth() int {
	w, _, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 0
	}
	return w
}

// doneRows lists the successful jobs with one row per array. Arrays that are
// still in the queue or have failures are listed there with their count.
func doneRows(s *snapshot, o listOpts) []row {
	elsewhere := map[string]bool{}
	for _, g := range s.groups {
		elsewhere[g.Key] = true
	}
	for _, e := range s.fails {
		key, _, _ := strings.Cut(e.ID, "_")
		elsewhere[key] = true
	}
	var rows []row
	for _, j := range endedJobs(s.acct, func(e acctEntry) bool { return e.State == "COMPLETED" }) {
		if elsewhere[j.key] || !o.match(j.key, j.last.Name) {
			continue
		}
		rows = append(rows, row{key: "done " + j.key, id: j.key, array: j.array, text: fmt.Sprintf("%-8s %-18s %-10s %-9s  %s  %s",
			j.key, trunc(j.last.Name, 18), j.tasks(), endTime(j.last.End), green(fmt.Sprintf("%-10s", j.took())), usedMem(j.peak))})
	}
	return rows
}

// usedMem compares the peak memory of an ended job with its request.
func usedMem(e acctEntry) string {
	if e.RSS == 0 {
		return ""
	}
	return level(e.RSS, memKib(e.reqMem()), "used "+hbytes(e.RSS)+" of "+e.reqMem())
}

// bar draws a part of a whole in eighths of a character cell.
func bar(part, whole int64, width int) string {
	if whole <= 0 {
		return strings.Repeat("░", width)
	}
	eighths := int(min(max(0, part), whole) * int64(width) * 8 / whole)
	out := strings.Repeat("█", eighths/8)
	if rest := eighths % 8; rest > 0 {
		out += string([]rune("▏▎▍▌▋▊▉")[rest-1])
	}
	return out + strings.Repeat("░", width-len([]rune(out)))
}

// level colours a text by how close a value is to its limit.
func level(value, limit int64, text string) string {
	if limit > 0 {
		switch pct := value * 100 / limit; {
		case pct >= 90:
			return red(text)
		case pct >= 75:
			return yellow(text)
		}
	}
	return text
}
