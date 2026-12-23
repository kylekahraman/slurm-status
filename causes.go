package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// cause is one reason for failures, with all the tasks it stopped.
type cause struct {
	Reason string     `json:"reason"`
	At     string     `json:"at,omitempty"`  // last line of the project in the traceback
	Log    string     `json:"log,omitempty"` // of one of the tasks
	Tasks  int        `json:"tasks"`
	Jobs   []causeJob `json:"jobs"`
}

type causeJob struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Tasks   string `json:"tasks,omitempty"` // such as 1-3,7
	Count   int    `json:"count"`
	Total   int    `json:"total"`
	Ended   string `json:"ended"`
	Rerun   bool   `json:"can_rerun"`
	RerunAs string `json:"rerun_as,omitempty"`
	nums    []int
}

const maxLogs = 80

var frameRe = regexp.MustCompile(`^\s*File "([^"]+)", line (\d+)`)

// placeOf finds the last line of the project's own code in the traceback that
// ends at line at.
func placeOf(lines []string, at int, work string) string {
	for i := at; i >= max(0, at-200); i-- {
		if m := frameRe.FindStringSubmatch(lines[i]); m != nil {
			if strings.Contains(m[1], "site-packages") || strings.Contains(m[1], "/lib/python") || strings.HasPrefix(m[1], "<") {
				continue
			}
			path := m[1]
			if rel, err := filepath.Rel(work, path); err == nil && !strings.HasPrefix(rel, "..") {
				path = rel
			}
			return path + ":" + m[2]
		}
		if strings.HasPrefix(lines[i], "Traceback") {
			break
		}
	}
	return ""
}

// findCauses groups failed tasks by their error. Unlike the job list, which
// shows the newest error of an array, it looks at every task.
func findCauses(rows []acctEntry) []*cause {
	find := logFinder(rows)
	var causes []*cause
	byText := map[string]*cause{}
	total := map[string]int{}
	for _, e := range rows {
		key, _, _ := strings.Cut(e.ID, "_")
		total[key]++
	}
	read := 0
	for _, e := range failedEntries(rows) {
		job, index, isTask := strings.Cut(e.ID, "_")
		text, at, log := reason(e, nil), "", ""
		group := ""
		if needsLog(e) {
			if read < maxLogs {
				read++
				log = find(e)
			}
			if lines, err := tailLines(log, logTailBytes); err == nil {
				if i := errorIndex(lines); i >= 0 {
					text, at = cleanError(lines[i]), placeOf(lines, i, e.WorkDir)
				} else {
					text += ", empty log"
				}
			} else {
				text += noLog
				group = job // unknown, so not the same as in other jobs
			}
		}
		if group == "" {
			group = numberRe.ReplaceAllString(text, "N")
		}
		c := byText[group]
		if c == nil {
			c = &cause{Reason: text, At: at, Log: log}
			byText[group] = c
			causes = append(causes, c)
		}
		c.Tasks++
		var j *causeJob
		for i := range c.Jobs {
			if c.Jobs[i].ID == job {
				j = &c.Jobs[i]
			}
		}
		if j == nil {
			c.Jobs = append(c.Jobs, causeJob{ID: job, Name: e.Name, Total: total[job], Ended: e.End})
			j = &c.Jobs[len(c.Jobs)-1]
			if s, err := loadSubmission(job); err == nil {
				j.Rerun = true
				if n := len(s.RerunAs); n > 0 {
					j.RerunAs = s.RerunAs[n-1]
				}
			}
		}
		j.Count++
		if n, err := strconv.Atoi(index); isTask && err == nil {
			j.nums = append(j.nums, n)
			j.Tasks = compactRange(j.nums)
		}
	}
	return causes
}

// causeText is the short form for programs that pay per word.
func causeText(causes []*cause) string {
	var b strings.Builder
	const most = 8
	for i, c := range causes {
		if i == most {
			fmt.Fprintf(&b, "+%d more causes\n", len(causes)-most)
			break
		}
		fmt.Fprintf(&b, "%d. %s\n", i+1, trunc(c.Reason, 300))
		if c.At != "" {
			fmt.Fprintf(&b, "   at %s\n", c.At)
		}
		for k, j := range c.Jobs {
			if k == most {
				fmt.Fprintf(&b, "   +%d more jobs\n", len(c.Jobs)-most)
				break
			}
			fmt.Fprintf(&b, "   %s %s", j.ID, j.Name)
			if j.Tasks != "" {
				fmt.Fprintf(&b, ", tasks %s (%d of %d)", j.Tasks, j.Count, j.Total)
			}
			switch {
			case j.RerunAs != "":
				b.WriteString(", already rerun as " + j.RerunAs)
			case !j.Rerun:
				b.WriteString(", cannot be rerun")
			}
			b.WriteByte('\n')
		}
		if c.Log != "" {
			fmt.Fprintf(&b, "   log %s\n", c.Log)
		}
	}
	return b.String()
}

// acctOf returns the tasks of the given jobs, or all of the last 24 hours.
func acctOf(ids []string) ([]acctEntry, error) {
	if len(ids) == 0 {
		return loadAcct(false)
	}
	for _, id := range ids {
		if strings.Trim(id, "0123456789_") != "" || id == "" {
			return nil, fmt.Errorf("%q is not a job ID", id)
		}
	}
	out, err := query(15*time.Second, "sacct", "-j", strings.Join(ids, ","), "-X", "-n", "-P", acctFormat)
	return parseAcct(out), err
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// cmdCauses is slurm f for programs, or for chosen jobs.
func cmdCauses(ids []string, asJSON bool) error {
	rows, err := acctOf(ids)
	if err != nil {
		return err
	}
	causes := findCauses(rows)
	if asJSON {
		return printJSON(append([]*cause{}, causes...))
	}
	if len(causes) == 0 {
		if len(ids) > 0 && len(rows) == 0 {
			return fmt.Errorf("Slurm knows no job %s", strings.Join(ids, ", "))
		}
		fmt.Println("no failed tasks")
		return nil
	}
	fmt.Print(causeText(causes))
	return nil
}

type taskInfo struct {
	ID      string `json:"id"`
	Subject string `json:"subject,omitempty"`
	State   string `json:"state"`
	Seconds int64  `json:"seconds"`
	RSS     int64  `json:"max_rss_kib,omitempty"`
}

// cmdTaskBrief prints an array for programs: counts, times, and only those
// tasks that are not simply done.
func cmdTaskBrief(id string, asJSON bool) error {
	key, _, _ := strings.Cut(id, "_")
	if !allDigits(key) {
		return fmt.Errorf("%q is not a job ID", id)
	}
	s := takeSnapshot(nil, key, false, true)
	items, g := arrayTasks(s, key)
	if len(items) == 0 {
		return fmt.Errorf("Slurm knows no job %s", key)
	}
	var started []acctEntry
	for _, it := range items {
		if it.State != "PENDING" {
			started = append(started, it.acctEntry)
		}
	}
	subjects := loadSubjects(started, append(append([]acctEntry{}, s.arrays[key]...), s.acct...))
	slices.SortFunc(items, func(a, b taskItem) int { return a.num - b.num })
	infos := []taskInfo{}
	states := map[string][]string{}
	var order []string
	for _, it := range items {
		infos = append(infos, taskInfo{it.ID, subjects[it.ID], it.State, it.secs, it.RSS})
		if states[it.State] == nil {
			order = append(order, it.State)
		}
		_, sub, _ := strings.Cut(it.ID, "_")
		states[it.State] = append(states[it.State], strings.TrimSpace(sub+" "+subjects[it.ID]))
	}
	if asJSON {
		return printJSON(infos)
	}
	total, waits := len(items), ""
	if g != nil {
		total = g.Total
		if g.Pend > 0 {
			waits = fmt.Sprintf("%d waiting: %s\n", g.Pend, g.Reason)
		}
	}
	name := items[0].Name
	if name == "" {
		name = g.Name
	}
	fmt.Printf("%s %s, %s\n", key, name, plural(total, "task"))
	if note := loadNotes(nil)[key]; note != "" {
		fmt.Println("note: " + note)
	}
	if sum := taskSummary(s, key, subjects); sum != "" {
		fmt.Println(sum)
	}
	for _, state := range order {
		if state == "COMPLETED" || state == "PENDING" {
			continue
		}
		list := states[state]
		more := ""
		if len(list) > 40 {
			list, more = list[:40], ", ..."
		}
		fmt.Printf("%s: %s%s\n", strings.ToLower(state), strings.Join(list, ", "), more)
	}
	fmt.Print(waits)
	if peak := peakOf(s.arrays[key]); peak.RSS > 0 {
		fmt.Printf("memory at most %s of %s\n", hbytes(peak.RSS), peak.reqMem())
	}
	if causes := findCauses(s.arrays[key]); len(causes) > 0 {
		fmt.Print(causeText(causes))
	}
	return nil
}

func peakOf(rows []acctEntry) (peak acctEntry) {
	for _, e := range rows {
		if e.RSS > peak.RSS {
			peak = e
		}
	}
	return
}

func printQueue() error {
	type job struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Part    string `json:"partition"`
		Memory  string `json:"memory"`
		Cpus    int    `json:"cpus"`
		Running int    `json:"running"`
		Waiting int    `json:"waiting"`
		Done    int    `json:"done"`
		Failed  int    `json:"failed"`
		Total   int    `json:"total"`
		Reason  string `json:"reason,omitempty"`
	}
	s := takeSnapshot(nil, "", false, false)
	if s.queueErr != nil {
		return s.queueErr
	}
	jobs := []job{}
	for _, g := range s.groups {
		reason := ""
		if g.Pend > 0 {
			reason = g.Reason
		}
		jobs = append(jobs, job{g.Key, g.Name, g.Part, g.Mem, g.Cpus, g.Run, g.Pend, g.Done, g.Failed, g.Total, reason})
	}
	return printJSON(jobs)
}

// data is the cluster for programs.
func (c *cluster) data() any {
	type nodeData struct {
		Name    string `json:"name"`
		State   string `json:"state"`
		Cpus    int64  `json:"cpus"`
		Free    int64  `json:"free_cpus"`
		MemFree int64  `json:"free_mem_kib"`
	}
	type partData struct {
		Name    string            `json:"name"`
		Default bool              `json:"default"`
		Up      bool              `json:"up"`
		MaxSec  int64             `json:"max_seconds"`
		PerCPU  int64             `json:"max_mem_per_cpu_kib"`
		Free    int64             `json:"free_cpus"`
		Waiting int               `json:"waiting"`
		Limits  map[string]string `json:"limits_per_person,omitempty"`
		PerJob  map[string]string `json:"limits_per_job,omitempty"`
	}
	nodes, parts := []nodeData{}, []partData{}
	for _, n := range c.nodes {
		nodes = append(nodes, nodeData{n.name, n.state, n.cpus, n.free, n.memFree})
	}
	for _, p := range c.parts {
		limits := map[string]string{}
		for k, v := range p.limits {
			if v != "" {
				limits[k] = v
			}
		}
		parts = append(parts, partData{p.name, p.byDefault, p.up, p.maxSec, p.memPerCPU, p.freeCPUs(), p.waiting, limits, p.jobLimits})
	}
	return map[string]any{"nodes": nodes, "partitions": parts}
}
