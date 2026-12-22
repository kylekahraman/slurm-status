package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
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

// taskRows lists the tasks of one array: failures, then running, waiting and
// ended ones, or the slowest first.
func taskRows(s *snapshot, key string, o taskOpts) []row {
	items, g := arrayTasks(s, key)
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
	longest := int64(0)
	for _, it := range items {
		longest = max(longest, it.secs)
	}
	rows := []row{{text: dim(fmt.Sprintf("%-14s %-12s %-10s %9s %-10s  %s", "TASK", "SUBJECT", "STATE", "TIME", "VS LONGEST", "DETAIL"))}}
	if len(items) == 0 {
		return append(rows, row{text: dim("loading...")})
	}
	above := ""
	for _, it := range items {
		subject := o.subjects[it.ID]
		if subject == "" {
			subject = "-"
		}
		state := fmt.Sprintf("%-10s", trunc(it.State, 10))
		took := fmt.Sprintf("%9s %s", fmtSec(it.secs), bar(it.secs, longest, 10))
		detail := ""
		var more []row
		switch {
		case it.rank == 0:
			state = red(state)
			detail = fmt.Sprintf("%-9s  ", endTime(it.End))
			if text := shortReason(it.acctEntry, o.reasons); text == above {
				detail += dim("same error")
			} else {
				detail, more = wrapReason(detail, text, 50, o.width)
				above = text
				if o.short {
					detail, more = fmt.Sprintf("%-9s  ", endTime(it.End))+red(text), nil
				}
			}
		case it.live != nil && g != nil:
			u, ok := s.usage[it.live.Raw]
			state = green(state)
			detail = memField(u.RSS, g.Mem, 11) + " " + cpuField(u, ok, g.Cpus) + " " + it.live.Left + " left  " + it.live.Node
		case it.State == "PENDING":
			state, took = yellow(state), strings.Repeat(" ", 20)
		default:
			state, detail = dim(state), fmt.Sprintf("%-9s  ", endTime(it.End))+usedMem(it.acctEntry)
		}
		rows = append(rows, row{key: it.ID, id: it.ID, text: fmt.Sprintf("%-14s %-12s %s %s  %s",
			trunc(it.ID, 14), trunc(subject, 12), state, took, detail)})
		rows = append(rows, more...)
	}
	return rows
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
			who = it.ID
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
		fmt.Println(r.text)
	}
	return nil
}
