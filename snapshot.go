package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// slowEvery limits the calls whose answers change slowly: Slurm writes sstat
// counters every 30-60 s, and history only changes when a job ends.
const slowEvery = 30 * time.Second

type task struct {
	ID, Raw, Elapsed, Left, Node string
}

type usage struct {
	RSS   int64   // KiB, highest step
	Cores float64 // average since the start
}

type jobGroup struct {
	Key, Name, Part, Mem, Reason, Range, Dep string
	Cpus, Run, Pend, Done, Failed, Total     int
	Tasks                                    []task
	Usage                                    usage // highest memory and mean cores over the sampled tasks
	Sampled                                  int
}

type acctEntry struct {
	ID, State, Elapsed, ExitCode, End, Part, Raw string
	ReqMem, Cpus, Limit, WorkDir, Name           string
	RSS                                          int64 // KiB, highest step; only without -X
}

// reqMem is the memory request of the whole job. Slurm marks a request per
// CPU with a c, as in 4Gc.
func (e acctEntry) reqMem() string {
	if n, err := strconv.ParseInt(e.Cpus, 10, 64); err == nil && strings.HasSuffix(e.ReqMem, "c") {
		return hbytes(memKib(reqmem(e.ReqMem)) * n)
	}
	return reqmem(e.ReqMem)
}

type snapshot struct {
	groups            []*jobGroup
	acct              []acctEntry
	arrays            map[string][]acctEntry
	usage             map[string]usage
	fs, io            string
	queueAt, slowAt   time.Time
	diskAt            time.Time
	diskR, diskW      int64
	queueErr, acctErr error
	runN, pendN, cpus int
	runMem            int64
	doneN, cancelN    int
	fails             []acctEntry
}

func isFailState(state string) bool {
	for _, p := range []string{"FAILED", "TIMEOUT", "OUT_OF_MEMORY", "NODE_FAIL", "BOOT_FAIL", "DEADLINE"} {
		if strings.HasPrefix(state, p) {
			return true
		}
	}
	return false
}

const queueFormat = "%i|%T|%M|%L|%m|%C|%r|%R|%P|%A|%E|%j"

func parseQueue(out string) []*jobGroup {
	var order []*jobGroup
	groups := map[string]*jobGroup{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "|", 12)
		if len(f) < 12 {
			continue
		}
		id := f[0]
		key, sub, _ := strings.Cut(id, "_")
		g := groups[key]
		if g == nil {
			g = &jobGroup{Key: key, Name: f[11], Part: f[8], Mem: reqmem(f[4]), Reason: f[6], Dep: parseDep(f[10])}
			g.Cpus, _ = strconv.Atoi(f[5])
			groups[key] = g
			order = append(order, g)
		}
		if f[1] == "RUNNING" {
			g.Run++
			g.Tasks = append(g.Tasks, task{ID: id, Raw: f[9], Elapsed: f[2], Left: f[3], Node: f[7]})
			continue
		}
		g.Reason = f[6]
		n := 1
		if strings.HasPrefix(sub, "[") {
			g.Range, _, _ = strings.Cut(strings.Trim(sub, "[]"), "%")
			n = max(1, parseRangeSize(g.Range))
		}
		g.Pend += n
	}
	for _, g := range order {
		g.Total = g.Run + g.Pend
	}
	return order
}

// parseDep extracts the first job from "afterok:123_*(unfulfilled),...".
func parseDep(v string) string {
	_, v, ok := strings.Cut(v, ":")
	if !ok {
		return ""
	}
	if i := strings.IndexFunc(v, func(r rune) bool { return (r < '0' || r > '9') && r != '_' && r != '*' }); i >= 0 {
		v = v[:i]
	}
	return v
}

const acctFormat = "--format=JobID,State,Elapsed,ExitCode,End,Partition,JobIDRaw,MaxRSS,ReqMem,NCPUS,Timelimit,WorkDir,JobName"

func parseAcct(out string) []acctEntry {
	var rows []acctEntry
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "|", 13)
		if len(f) < 13 {
			continue
		}
		if job, _, step := strings.Cut(f[0], "."); step {
			if n := len(rows); n > 0 && rows[n-1].ID == job {
				rows[n-1].RSS = max(rows[n-1].RSS, memKib(f[7]))
			}
			continue
		}
		state, _, _ := strings.Cut(f[1], " ") // "CANCELLED by 1234"
		rows = append(rows, acctEntry{ID: f[0], State: state, Elapsed: f[2], ExitCode: f[3], End: f[4], Part: f[5],
			Raw: f[6], RSS: memKib(f[7]), ReqMem: f[8], Cpus: f[9], Limit: f[10], WorkDir: f[11], Name: f[12]})
	}
	return rows
}

// loadAcct returns the jobs of the last 24 hours, so a failure from the
// evening is still visible the next morning. The steps hold the memory use, but
// take Slurm about three times as long.
func loadAcct(steps bool) ([]acctEntry, error) {
	args := []string{"-S", "now-24hours", "-n", "-P", acctFormat}
	if !steps {
		args = append(args, "-X")
	}
	out, err := query(15*time.Second, "sacct", args...)
	return parseAcct(out), err
}

// failedEntries returns the failures, newest first.
func failedEntries(rows []acctEntry) []acctEntry {
	var fails []acctEntry
	for _, e := range rows {
		if isFailState(e.State) {
			fails = append(fails, e)
		}
	}
	sort.SliceStable(fails, func(i, j int) bool { return fails[i].End > fails[j].End })
	return fails
}

// loadUsage samples all given jobs, by raw ID, in one sstat call.
func loadUsage(elapsed map[string]string) map[string]usage {
	res := map[string]usage{}
	if len(elapsed) == 0 {
		return res
	}
	ids := make([]string, 0, len(elapsed))
	for raw := range elapsed {
		ids = append(ids, raw)
	}
	out := runCmd(15*time.Second, "sstat", "-a", "-j", strings.Join(ids, ","), "-n", "-P", "--format=JobID,NTasks,AveCPU,MaxRSS")
	seen := map[string]bool{} // an array leader's ID lists its sibling tasks again
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "|")
		if len(f) < 4 || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		raw, _, _ := strings.Cut(f[0], ".")
		u := res[raw]
		u.RSS = max(u.RSS, memKib(f[3]))
		if secs := elapsedSec(elapsed[raw]); secs > 0 {
			n, _ := strconv.Atoi(f[1])
			u.Cores += float64(elapsedSec(f[2])) * float64(max(1, n)) / float64(secs)
		}
		res[raw] = u
	}
	return res
}

func loadArrays(ids []string) map[string][]acctEntry {
	res := map[string][]acctEntry{}
	if len(ids) == 0 {
		return res
	}
	out := runCmd(15*time.Second, "sacct", "-j", strings.Join(ids, ","), "-n", "-P", acctFormat)
	for _, e := range parseAcct(out) {
		key, _, _ := strings.Cut(e.ID, "_")
		res[key] = append(res[key], e)
	}
	return res
}

// takeSnapshot collects everything the dashboard shows. The number of Slurm
// calls does not grow with the number of jobs. prev is the last snapshot, or
// nil; focus is an array whose finished tasks are wanted as well; steps adds
// the memory use of ended jobs.
func takeSnapshot(prev *snapshot, focus string, force, steps bool) *snapshot {
	start := time.Now()
	s := &snapshot{diskAt: start}
	s.diskR, s.diskW = readDiskSectors()
	slow := prev == nil || force || start.Sub(prev.slowAt) >= slowEvery

	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	history := func() { s.acct, s.acctErr = loadAcct(steps) }
	if slow {
		run(history)
		run(func() { s.fs = fsLine() })
	} else {
		s.fs = prev.fs
	}

	out, err := query(15*time.Second, "squeue", "--me", "-h", "-t", "R,PD", "-o", queueFormat)
	s.queueAt = time.Now()
	if err != nil {
		s.queueErr = err
		if prev != nil {
			s.queueAt = prev.queueAt
			for _, g := range prev.groups {
				kept := *g // the screen may still be drawing the old one
				s.groups = append(s.groups, &kept)
			}
		}
	} else {
		s.groups = parseQueue(out)
	}

	elapsed := map[string]string{}
	var arrays []string
	changed := false
	for _, g := range s.groups {
		for _, t := range g.Tasks {
			elapsed[t.Raw] = t.Elapsed
		}
		if g.Run > 0 && strings.Contains(g.Tasks[0].ID, "_") {
			arrays = append(arrays, g.Key)
		}
	}
	if !slow {
		// A job started or ended: history and usage are out of date.
		old := 0
		for _, g := range prev.groups {
			for _, t := range g.Tasks {
				old++
				if _, ok := elapsed[t.Raw]; !ok {
					changed = true
				}
			}
		}
		changed = changed || old != len(elapsed)
		if changed {
			run(history)
		}
	}
	if focus != "" && !contains(arrays, focus) {
		arrays = append(arrays, focus)
	}
	missing := false
	if prev != nil && focus != "" {
		_, ok := prev.arrays[focus]
		missing = !ok
	}
	if slow || changed || missing {
		s.slowAt = start
		run(func() { s.usage = loadUsage(elapsed) })
		run(func() { s.arrays = loadArrays(arrays) })
	} else {
		s.slowAt, s.usage, s.arrays = prev.slowAt, prev.usage, prev.arrays
	}
	wg.Wait()

	if prev != nil && (s.acctErr != nil || !(slow || changed)) {
		s.acct = prev.acct
		if s.acctErr == nil {
			s.acctErr = prev.acctErr
		}
	}
	s.io = diskRate(prev, s)
	s.summarise()
	return s
}

func (s *snapshot) summarise() {
	for _, g := range s.groups {
		s.runN += g.Run
		s.pendN += g.Pend
		s.cpus += g.Run * g.Cpus
		s.runMem += int64(g.Run) * memKib(g.Mem)
		// Reset first: after a failed squeue the group carries old sums.
		g.Usage, g.Sampled, g.Done, g.Failed = usage{}, 0, 0, 0
		live := map[string]bool{}
		for _, t := range g.Tasks {
			live[t.ID] = true
			if u, ok := s.usage[t.Raw]; ok {
				g.Usage.RSS = max(g.Usage.RSS, u.RSS)
				g.Usage.Cores += u.Cores
				g.Sampled++
			}
		}
		if g.Sampled > 0 {
			g.Usage.Cores /= float64(g.Sampled)
		}
		g.Total = g.Run + g.Pend
		for _, e := range s.arrays[g.Key] {
			if live[e.ID] || e.State == "RUNNING" || e.State == "PENDING" {
				continue
			}
			g.Total++
			if e.State == "COMPLETED" {
				g.Done++
			} else if isFailState(e.State) {
				g.Failed++
			}
		}
	}
	cancelled := map[string]bool{}
	for _, e := range s.acct {
		switch e.State {
		case "COMPLETED":
			s.doneN++
		case "CANCELLED":
			key, _, _ := strings.Cut(e.ID, "_")
			cancelled[key] = true
		}
	}
	s.cancelN = len(cancelled)
	s.fails = failedEntries(s.acct)
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func readDiskSectors() (readSec, writeSec int64) {
	data, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		// Whole devices only; partitions would count twice.
		if _, err := os.Stat(filepath.Join("/sys/block", f[2])); err != nil {
			continue
		}
		r, _ := strconv.ParseInt(f[5], 10, 64)
		w, _ := strconv.ParseInt(f[9], 10, 64)
		readSec += r
		writeSec += w
	}
	return
}

// diskRate compares with the previous refresh. Without one, there is no
// interval to measure and the rate is left out.
func diskRate(prev, s *snapshot) string {
	if prev == nil || prev.diskR+prev.diskW == 0 {
		return ""
	}
	secs := s.diskAt.Sub(prev.diskAt).Seconds()
	if secs < 0.5 {
		return prev.io
	}
	rate := func(a, b int64) string { return hbytesB(int64(float64(max(0, b-a)*512) / secs)) }
	return "io r " + rate(prev.diskR, s.diskR) + "/s w " + rate(prev.diskW, s.diskW) + "/s"
}
