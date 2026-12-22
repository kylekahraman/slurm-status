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
	bars    bool // room for the share of the memory
	folded  map[string]bool
	filter  string
	reasons map[string]string // error lines by job ID
	all     map[string]bool   // sections shown in full
	width   int               // of the list, 0 to leave long errors on one line
	height  int               // lines to fill in the live view
}

func (o listOpts) match(id, name string) bool {
	f := strings.ToLower(o.filter)
	return strings.Contains(strings.ToLower(name), f) || strings.Contains(id, f)
}

// The sections share their columns, so that the eye can go down the screen:
// job, name, tasks, two times or sizes, and then what matters in that section.
func (o listOpts) columns(id, name, tasks, a, b, rest string) string {
	n := o.nameWidth()
	return strings.TrimRight(fmt.Sprintf("%-8s %-*s %-7s %-10s %-10s %s", id, n, ansi.Truncate(name, n, "…"), tasks, a, b, rest), " ")
}

// nameWidth gives long names the room that the other columns leave.
func (o listOpts) nameWidth() int { return min(30, max(18, o.width-85)) }

// jobRows builds the job tables of the dashboard and the live view.
func jobRows(s *snapshot, o listOpts) []row {
	type part struct {
		key, title, head string
		body             []row
		jobs, show       int // jobs may be more than rows: see failedTable
	}
	var parts []*part
	add := func(key, title, head string, body []row) {
		if len(body) > 0 {
			parts = append(parts, &part{key: key, title: title, head: head, body: body, jobs: len(body), show: len(body)})
		}
	}

	var running, queued []row
	for _, g := range s.groups {
		if !o.match(g.Key, g.Name) {
			continue
		}
		if g.Run > 0 {
			running = append(running, runningRow(g, o))
		} else {
			queued = append(queued, queuedRow(g, o))
		}
	}
	mem := o.memHead() + " CPU"
	if o.width == 0 || o.width >= 90 {
		mem += "     WHERE"
	}
	add("RUNNING", fmt.Sprintf("RUNNING (%d)", len(running)), o.columns("JOBID", "NAME", "TASKS", "ELAPSED", "LEFT", mem), running)
	add("QUEUED", fmt.Sprintf("QUEUED (%d)", len(queued)), o.columns("JOBID", "NAME", "TASKS", "MEM", "PARTITION", "WAITING"), queued)
	short := o.live && o.filter == "" && !o.all["FAILED"]
	failed, jobs, tasks := failedTable(s, o, short)
	title := fmt.Sprintf("FAILED, LAST 24 H (%d)", jobs)
	if tasks > jobs {
		title = fmt.Sprintf("FAILED, LAST 24 H (%d jobs, %d tasks)", jobs, tasks)
	}
	add("FAILED", title, o.columns("JOBID", "NAME", "TASKS", "ENDED", "ERROR", ""), failed)
	if len(failed) > 0 {
		parts[len(parts)-1].jobs = jobs
	}
	if o.live {
		done := doneRows(s, o)
		add("DONE", fmt.Sprintf("DONE, LAST 24 H (%d)", len(done)), o.doneHead(), done)
	}

	// Every section shows its first jobs. The lines that are left on the
	// screen go to the sections that have more, one each in turn.
	room := o.height
	for _, p := range parts {
		if p.key == "FAILED" && o.limit > 0 {
			p.show = min(len(p.body), o.limit)
		}
		if o.live && o.filter == "" && !o.all[p.key] {
			p.show = min(len(p.body), firstJobs)
			if p.key == "FAILED" {
				p.show = min(len(p.body), firstFailed)
			}
		}
		room -= 2 // the title and an empty line
		if !o.folded[p.key] {
			room -= 1 + p.show
			if p.show < p.jobs {
				room--
			}
		}
	}
	grow := func(failed bool) {
		for given := true; o.live && given && room >= 0; {
			given = false
			for _, p := range parts {
				if room >= 0 && p.show < len(p.body) && !o.folded[p.key] && (p.key == "FAILED") == failed {
					p.show++
					room--
					given = true
				}
			}
		}
	}
	grow(false)
	grow(true) // failures only get what nobody else needs

	var rows []row
	for _, p := range parts {
		if len(rows) > 0 {
			rows = append(rows, row{})
		}
		head := row{text: dim(p.head)}
		if !o.live {
			rows = append(append(rows, row{text: cyan(p.title)}, head), p.body[:p.show]...)
			if p.show < p.jobs {
				rows = append(rows, row{text: dim(fmt.Sprintf("... %d more: slurm f", p.jobs-p.show))})
			}
			continue
		}
		mark := "▾ "
		if o.folded[p.key] {
			mark = "▸ "
		}
		rows = append(rows, row{key: "#" + p.key, text: cyan(mark + p.title)})
		if o.folded[p.key] {
			continue
		}
		if p.jobs == p.show+1 && p.show < len(p.body) {
			p.show++ // the row for the rest would take as much room
		}
		rows = append(append(rows, head), p.body[:p.show]...)
		if p.show < p.jobs {
			rows = append(rows, row{key: "+" + p.key, text: yellow(fmt.Sprintf("+ %d more", p.jobs-p.show))})
		} else if o.all[p.key] && p.jobs > firstFailed {
			rows = append(rows, row{key: "+" + p.key, text: dim("- show less")})
		}
	}
	return rows
}

const (
	firstJobs   = 5
	firstFailed = 3
)

func runningRow(g *jobGroup, o listOpts) row {
	t := g.Tasks[0]
	for _, other := range g.Tasks[1:] {
		if leftSec(other.Left) < leftSec(t.Left) {
			t = other
		}
	}
	memBar := ""
	if o.bars {
		memBar = level(g.Usage.RSS, memKib(g.Mem), usedShare(g.Usage.RSS, memKib(g.Mem))) + " "
	}
	tasks, where := "", shortNode(t.Node)
	if g.Total > 1 {
		tasks = fmt.Sprintf("%d/%d", g.Done, g.Total)
		where = fmt.Sprintf("%d running", g.Run)
		if g.Pend > 0 {
			where += fmt.Sprintf(", %d waiting", g.Pend)
		}
		if g.Failed > 0 {
			where = red(fmt.Sprintf("%d failed", g.Failed)) + ", " + where
		}
	}
	use := memField(g.Usage.RSS, g.Mem, 11) + " " + memBar + cpuField(g.Usage, g.Sampled > 0, g.Cpus)
	text := o.columns(g.Key, g.Name, tasks, t.Elapsed, t.Left, use)
	if o.width == 0 || o.width >= 90 {
		text += strings.Repeat(" ", 1+len(use)-len(strings.TrimRight(use, " "))) + where // columns cuts the end
	}
	if o.width == 0 || ansi.StringWidth(text)+2+len(g.Part) <= o.width {
		text += "  " + dim(g.Part)
	}
	return row{key: "run " + g.Key, id: g.Key, array: g.isArray(), text: text}
}

// waits says what a queued job is waiting for.
func (g *jobGroup) waits() string {
	if g.Dep == "" {
		return g.Reason
	}
	why := "after " + strings.TrimSuffix(g.Dep, "_*")
	if strings.HasSuffix(g.Dep, "_*") {
		why += " (all tasks)"
	}
	return why
}

func queuedRow(g *jobGroup, o listOpts) row {
	tasks := ""
	if g.isArray() {
		tasks = fmt.Sprint(g.Total)
	}
	return row{key: "run " + g.Key, id: g.Key, array: g.isArray(), text: o.columns(g.Key, g.Name, tasks, shortMem(memKib(g.Mem)), trunc(g.Part, 10), g.waits())}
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

// tasks counts the tasks with the wanted state, of all that ended.
func (j *endedJob) tasks() string {
	switch {
	case !j.array:
		return ""
	case j.count < j.total:
		return fmt.Sprintf("%d/%d", j.count, j.total)
	}
	return fmt.Sprint(j.count)
}

var numberRe = regexp.MustCompile(`[0-9]+(\.[0-9]+)?`)

// failCause is one error with the jobs that it stopped.
type failCause struct {
	reason string
	jobs   []*endedJob
	tasks  int
}

// failCauses groups the failed jobs by their error, newest first.
func failCauses(s *snapshot, o listOpts) (causes []*failCause, jobs, tasks int) {
	byText := map[string]*failCause{}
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
			c = &failCause{reason: text}
			byText[key] = c
			causes = append(causes, c)
		}
		c.jobs = append(c.jobs, j)
		c.tasks += j.count
	}
	return causes, jobs, tasks
}

// failedTable lists the failed jobs with one line each. Jobs with the same
// error stand together, and only the first one repeats it. The short table
// has the newest job of each error only.
func failedTable(s *snapshot, o listOpts, short bool) (rows []row, jobs, tasks int) {
	causes, jobs, tasks := failCauses(s, o)
	for _, c := range causes {
		for i, j := range c.jobs {
			text := dim("same error")
			if i == 0 {
				text = red(c.reason)
				if n := len(c.jobs); short && n > 1 {
					text = fmt.Sprintf("%d jobs: ", n) + text
				}
			} else if short {
				break
			}
			rows = append(rows, row{key: "fail " + j.key, id: j.key, array: j.array, text: o.columns(j.key, j.last.Name, j.tasks(), endTime(j.last.End), "", "")})
			at := len(o.columns("", "", "", "", "x", "")) - 1
			r := &rows[len(rows)-1]
			r.text += strings.Repeat(" ", max(1, at-ansi.StringWidth(r.text))) + text
		}
	}
	return rows, jobs, tasks
}

// failedRows lists the failed jobs with one row per array, and counts the
// failed tasks behind them. Jobs that failed for the same reason stand
// together under it; numbers in the message may differ.
func failedRows(s *snapshot, o listOpts) (rows []row, jobs, tasks int) {
	causes, jobs, tasks := failCauses(s, o)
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
		mem := ""
		if e := j.peak; e.RSS > 0 {
			mem = memField(e.RSS, e.reqMem(), 11)
			if o.bars {
				mem += " " + level(e.RSS, memKib(e.reqMem()), usedShare(e.RSS, memKib(e.reqMem())))
			}
		}
		rows = append(rows, row{key: "done " + j.key, id: j.key, array: j.array, text: o.columns(j.key, j.last.Name, j.tasks(), endTime(j.last.End), j.took(), mem)})
	}
	return rows
}

func (o listOpts) doneHead() string {
	return o.columns("JOBID", "NAME", "TASKS", "ENDED", "TOOK", o.memHead())
}

// memHead names the columns for used and requested memory, and its share.
func (o listOpts) memHead() string {
	if o.bars {
		return "MEM USED/ASKED  "
	}
	return "MEM        "
}

// usedMem compares the peak memory of an ended job with its request.
func usedMem(e acctEntry) string {
	if e.RSS == 0 {
		return ""
	}
	return level(e.RSS, memKib(e.reqMem()), "used "+shortMem(e.RSS)+" of "+shortMem(memKib(e.reqMem())))
}

// shortMem keeps sizes to five characters, whatever unit was asked for.
func shortMem(kib int64) string {
	if kib >= 100<<20 && kib < 1<<30 {
		return fmt.Sprintf("%dG", (kib+1<<19)>>20)
	}
	text := hbytes(kib)
	if text == "" {
		return "?"
	}
	return strings.Replace(text, ".0", "", 1)
}

// memText is used and requested memory with a bar.
func memText(rss, req int64, width int) string {
	return level(rss, req, share(rss, req, width, heat(rss, req))+"  "+shortMem(rss)+" used of "+shortMem(req))
}

// bar draws a part of a whole on a dark track. The squares are lower than the
// line, so bars below each other stay apart.
func bar(part, whole int64, width int, paint func(string) string) string {
	n := 0
	if whole > 0 {
		n = int((min(max(0, part), whole)*int64(width) + whole/2) / whole)
		if n == 0 && part > 0 {
			n = 1
		}
	}
	rest := "■"
	if !colorsOn {
		rest = "·"
	}
	return paint(strings.Repeat("■", n)) + color(ansiTrack, strings.Repeat(rest, width-n))
}

// heat is the colour of a bar that should not get full.
func heat(value, limit int64) func(string) string {
	return func(s string) string {
		if hot := level(value, limit, s); hot != s {
			return hot
		}
		return cyan(s)
	}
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
