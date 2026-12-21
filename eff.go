package main

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// effTask is the CPU time that one task used of the time it had.
type effTask struct {
	id, name    string // for sstat, and as shown
	state       string
	cpus        int64
	wall, cpu   int64 // seconds
	limit       int64
	rss, reqMem int64 // KiB
}

// effJob sums up the tasks of one job that can be measured.
type effJob struct {
	key, name string
	tasks     []effTask
	live      bool // only running tasks so far
}

const effFormat = "--format=JobID,JobIDRaw,State,Elapsed,TotalCPU,MaxRSS,AllocCPUS,AllocNodes,ReqMem,Timelimit,JobName"

// minMeasured leaves out tasks that ended before their use says anything.
const minMeasured = 10

// parseEff reads sacct with steps, whose memory use goes to their job. Tasks
// that did not complete are left out, except running ones, which come second.
func parseEff(out string) (jobs []*effJob, running map[string]string) {
	byKey := map[string]*effJob{}
	raw := map[string]string{}
	running = map[string]string{}
	last := (*effTask)(nil)
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "|", 11)
		if len(f) < 11 {
			continue
		}
		if id, _, step := strings.Cut(f[0], "."); step {
			if last != nil && last.id == id {
				last.rss = max(last.rss, memKib(f[5]))
			}
			continue
		}
		last = nil
		if f[2] != "COMPLETED" && f[2] != "RUNNING" {
			continue
		}
		key, _, _ := strings.Cut(f[0], "_")
		j := byKey[key]
		if j == nil {
			j = &effJob{key: key, name: f[10]}
			byKey[key] = j
			jobs = append(jobs, j)
		}
		t := effTask{id: f[0], name: f[0], state: f[2], wall: elapsedSec(f[3]), cpu: elapsedSec(f[4]), limit: elapsedSec(f[9])}
		t.cpus, _ = strconv.ParseInt(f[6], 10, 64)
		nodes, _ := strconv.ParseInt(f[7], 10, 64)
		t.reqMem = memKib(reqmem(f[8])) * max(1, nodes)
		if strings.HasSuffix(f[8], "c") {
			t.reqMem = memKib(reqmem(f[8])) * t.cpus
		}
		j.tasks = append(j.tasks, t)
		last = &j.tasks[len(j.tasks)-1]
		if t.state == "RUNNING" {
			running[f[1]] = f[3]
			raw[f[0]] = f[1]
		}
	}
	for _, j := range jobs {
		for i := range j.tasks {
			if r := raw[j.tasks[i].id]; r != "" {
				j.tasks[i].id = r // sstat knows only this one
			}
		}
	}
	return jobs, running
}

// measured keeps the completed tasks, or the running ones if none has ended:
// what a task does at its start is not typical of all of it.
func (j *effJob) measured(use map[string]usage) {
	var done, live []effTask
	for _, t := range j.tasks {
		if t.wall < minMeasured || t.cpus < 1 {
			continue
		}
		if t.state == "COMPLETED" {
			done = append(done, t)
		} else if u, ok := use[t.id]; ok {
			t.cpu, t.rss = int64(u.Cores*float64(t.wall)), u.RSS
			live = append(live, t)
		}
	}
	j.tasks = done
	if len(done) == 0 {
		j.tasks, j.live = live, true
	}
}

func loadEff(ids []string) ([]*effJob, error) {
	args := []string{"-n", "-P", effFormat}
	if len(ids) == 0 {
		args = append(args, "-S", "now-24hours")
	} else {
		for _, id := range ids {
			if id == "" || strings.Trim(id, "0123456789_") != "" {
				return nil, fmt.Errorf("%q is not a job ID", id)
			}
		}
		args = append(args, "-j", strings.Join(ids, ","))
	}
	out, err := query(20*time.Second, "sacct", args...)
	if err != nil {
		return nil, err
	}
	all, running := parseEff(out)
	use := loadUsage(running)
	var jobs []*effJob
	for _, j := range all {
		if j.measured(use); len(j.tasks) > 0 {
			jobs = append(jobs, j)
		}
	}
	return jobs, nil
}

func median(v []int64) int64 {
	v = slices.Sorted(slices.Values(v))
	return v[len(v)/2]
}

// share is the part of the reserved CPU time that was used, and idle the
// reserved CPU seconds that were not.
func (j *effJob) share() (share float64, idle int64) {
	var used, had int64
	for _, t := range j.tasks {
		used += t.cpu
		had += t.wall * t.cpus
	}
	return float64(used) / float64(had), max(0, had-used)
}

// peak is the most memory that a task used, and its request.
func (j *effJob) peak() (rss, req int64) {
	for _, t := range j.tasks {
		rss, req = max(rss, t.rss), max(req, t.reqMem)
	}
	return
}

func percent(share float64) string { return fmt.Sprintf("%.0f%%", 100*share) }

func plural(n int, word string) string {
	if n != 1 {
		word += "s"
	}
	return fmt.Sprintf("%d %s", n, word)
}

// report describes the use of one job, and what would improve it. It names a
// cause only where the numbers show one.
func (j *effJob) report() string {
	timeline := j.timeline()
	var b strings.Builder
	var wall, cpu, wait []int64
	low, high, cores := math.Inf(1), 0.0, 0.0
	cpus, limit := int64(0), int64(0)
	for _, t := range j.tasks {
		share := float64(t.cpu) / float64(t.wall*t.cpus)
		low, high = min(low, share), max(high, share)
		cores = max(cores, float64(t.cpu)/float64(t.wall))
		wall, cpu = append(wall, t.wall), append(cpu, t.cpu)
		wait = append(wait, max(0, t.wall-t.cpu))
		cpus, limit = max(cpus, t.cpus), max(limit, t.limit)
	}
	share, _ := j.share()
	rss, req := j.peak()
	what := "completed"
	if j.live {
		what = "running"
	}
	fmt.Fprintf(&b, "%s %s: %s measured, %s each\n", j.key, j.name, plural(len(j.tasks), what+" task"), plural(int(cpus), "CPU"))
	fmt.Fprintf(&b, "cpu     %s used", percent(share))
	if len(j.tasks) > 1 {
		fmt.Fprintf(&b, " (%s to %s per task)", percent(low), percent(high))
	}
	fmt.Fprintf(&b, "; median task: %s long, %s of CPU time\n", fmtSec(median(wall)), fmtSec(median(cpu)))
	if rss > 0 && req > 0 {
		fmt.Fprintf(&b, "memory  %s used at most of %s\n", hbytes(rss), hbytes(req))
	}
	if limit > 0 {
		fmt.Fprintf(&b, "time    %s at most of %s\n", fmtSec(slices.Max(wall)), fmtSec(limit))
	}

	var advice []string
	if cpus > 1 && cores < 0.7*float64(cpus) {
		need := max(1, int64(math.Ceil(cores-0.1)))
		advice = append(advice, fmt.Sprintf("No task kept more than %.1f of its %d CPUs busy. Ask for --cpus-per-task=%d, or give the program more threads or workers.", cores, cpus, need))
	}
	if cpus == 1 && share < 0.8 {
		text := fmt.Sprintf("A task waits %s of its %s, mostly for files: with one CPU, idle threads are not the reason.", fmtSec(median(wait)), fmtSec(median(wall)))
		if len(wait) >= 5 {
			sorted := slices.Sorted(slices.Values(wait))
			n := len(sorted)
			from, to := sorted[n/10], sorted[n-1-n/10]
			text += fmt.Sprintf(" Most tasks wait %s to %s.", fmtSec(from), fmtSec(to))
		}
		if timeline == "" {
			text += " Look for the gap in the log: before the first line of the program it is Python loading its packages, later it is reading or writing data."
		} else {
			text += " The timeline shows when."
		}
		advice = append(advice, text,
			"If it is the start: run several subjects in one task, so that the packages load once, or load them from the disk of the node.",
			"If it is the data: copy the input to $TMPDIR once and work there.")
	}
	if share > 1.1 {
		advice = append(advice, "The program uses more CPU time than it reserved. Set its number of threads to --cpus-per-task.")
	}
	const gib = 1 << 20
	if !j.live && req >= 4*gib && rss > 0 {
		if better := int64(math.Ceil(float64(rss)*1.25/gib)) * gib; better <= req*3/4 {
			advice = append(advice, fmt.Sprintf("--mem=%dG is enough, with a quarter to spare.", better/gib))
		} else if rss > req*92/100 {
			advice = append(advice, "Memory is almost full. Ask for more before a larger subject fails.")
		}
	}
	if longest := slices.Max(wall); !j.live && limit > 3600 && longest*4 < limit {
		advice = append(advice, fmt.Sprintf("--time=%s is enough. Slurm can fit shorter jobs into gaps, so they may start sooner.", limitFor(longest)))
	}
	if len(advice) == 0 {
		advice = []string{"Nothing to change."}
	}
	for _, a := range advice {
		b.WriteString("- " + a + "\n")
	}
	if timeline == "" {
		timeline = "no timeline: only jobs started with slurm run, slurm submit or cluster_submit record one\n"
	}
	return b.String() + "\n" + timeline
}

// timeline shows the phases of the task with the median time. All tasks of an
// array do the same, so one is enough; the ID of a task shows that one.
func (j *effJob) timeline() string {
	tasks := slices.Clone(j.tasks)
	slices.SortFunc(tasks, func(a, b effTask) int { return int(a.wall - b.wall) })
	for i := range tasks { // from the middle outwards, in case that one has none
		at := len(tasks)/2 + (i+1)/2*(1-i%2*2)
		if at < 0 || at >= len(tasks) {
			continue
		}
		if text := timelineText(tasks[at].name, loadTimeline(tasks[at].name)); text != "" {
			return text
		}
	}
	return ""
}

// limitFor is a time limit with twice the longest time, in steps of ten minutes.
func limitFor(sec int64) string {
	minutes := (sec*2/600 + 1) * 10
	return fmt.Sprintf("%02d:%02d:00", minutes/60, minutes%60)
}

// effOutput reports on the given job, or compares all jobs of the last day.
func effOutput(ids ...string) (string, error) {
	jobs, err := loadEff(ids)
	if err != nil {
		return "", err
	}
	if len(jobs) == 0 {
		return "", errors.New("nothing to measure: no completed or running task longer than 10 seconds")
	}
	var b strings.Builder
	if len(ids) > 0 {
		for i, j := range jobs {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(j.report())
		}
		return b.String(), nil
	}
	slices.SortStableFunc(jobs, func(x, y *effJob) int {
		_, a := x.share()
		_, b := y.share()
		return int(b - a)
	})
	b.WriteString(dim(fmt.Sprintf("%-8s %-20s %6s %5s %6s %10s  %s", "JOBID", "NAME", "TASKS", "CPUS", "USED", "IDLE CPU-H", "MEMORY")) + "\n")
	for i, j := range jobs {
		if i == 25 {
			fmt.Fprintf(&b, "+ %d more\n", len(jobs)-i)
			break
		}
		share, idle := j.share()
		rss, req := j.peak()
		used := fmt.Sprintf("%6s", percent(share))
		if share < 0.5 {
			used = red(used)
		} else if share < 0.8 {
			used = yellow(used)
		}
		fmt.Fprintf(&b, "%-8s %-20s %6d %5d %s %10.1f  %s of %s\n", j.key, trunc(j.name, 20), len(j.tasks), j.tasks[0].cpus,
			used, float64(idle)/3600, hbytes(rss), hbytes(req))
	}
	b.WriteString(dim("why, and what to change: slurm eff <id>") + "\n")
	return b.String(), nil
}
