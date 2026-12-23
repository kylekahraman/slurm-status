package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func cmdQueue() {
	fmt.Printf("%-20s %-16s %-9s %-9s %-10s %-10s %-5s %s\n",
		"JOBID", "NAME", "STATE", "PARTITION", "ELAPSED", "LEFT", "MEM", "NODE/REASON")
	out, err := query(8*time.Second, "squeue", "--me", "-h", "-o", "%i|%j|%T|%M|%L|%m|%R|%P")
	must(err)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "|")
		for len(f) < 8 {
			f = append(f, "")
		}
		id, name, state, elapsed, left, mem, detail, part := f[0], f[1], f[2], f[3], f[4], f[5], f[6], f[7]
		if state == "PENDING" {
			left = "-"
		}
		fmt.Printf("%-20s %-16s %-9s %-9s %-10s %-10s %-5s %s\n",
			trunc(id, 20), trunc(name, 16), state, part, elapsed, left, reqmem(mem), trimSpaceLine(detail))
	}
}

// cmdHistory lists the last n jobs, newest first, with one row per array.
func cmdHistory(n int) {
	rows, err := loadAcct(true)
	must(err)
	jobs := endedJobs(rows, func(acctEntry) bool { return true })
	fmt.Println(dim(fmt.Sprintf("%-8s %-20s %-10s %-9s  %-24s %s", "JOBID", "NAME", "TIME", "END", "RESULT", "MEMORY")))
	for _, line := range historyLines(rows, jobs[:min(n, len(jobs))]) {
		fmt.Println(line)
	}
}

func historyLines(rows []acctEntry, jobs []*endedJob) []string {
	tasks := map[string][]acctEntry{}
	for _, e := range rows {
		key, _, _ := strings.Cut(e.ID, "_")
		tasks[key] = append(tasks[key], e)
	}
	var lines []string
	for _, j := range jobs {
		count := map[string]int{}
		for _, e := range tasks[j.key] {
			size, state := 1, e.State
			if _, spec, ok := strings.Cut(e.ID, "_["); ok {
				size = max(1, parseRangeSize(strings.TrimSuffix(spec, "]")))
			}
			if isFailState(state) {
				state = "FAILED"
			}
			count[state] += size
		}
		var result []string
		visible := 0
		add := func(state, word string, paint func(string) string) {
			if count[state] == 0 {
				return
			}
			text := word
			if j.array {
				text = fmt.Sprintf("%d %s", count[state], word)
			}
			visible += len(text)
			if len(result) > 0 {
				visible += 2
			}
			result = append(result, paint(text))
		}
		add("FAILED", "failed", red)
		add("RUNNING", "running", cyan)
		add("PENDING", "waiting", yellow)
		add("COMPLETED", "done", green)
		add("CANCELLED", "cancelled", yellow)
		if len(result) == 0 { // rare states such as REQUEUED or PREEMPTED
			word := strings.ToLower(j.last.State)
			result, visible = []string{word}, len(word)
		}
		end := fmt.Sprintf("%-9s", endTime(j.last.End))
		lines = append(lines, strings.TrimRight(fmt.Sprintf("%-8s %-20s %-10s %s  %s%s %s",
			j.key, trunc(j.last.Name, 20), j.took(), dim(end),
			strings.Join(result, ", "), strings.Repeat(" ", max(0, 24-visible)), usedMem(j.peak)), " "))
	}
	return lines
}

func cmdDone() {
	rows, err := loadAcct(true)
	must(err)
	done := endedJobs(rows, func(e acctEntry) bool { return e.State == "COMPLETED" })
	if len(done) == 0 {
		fmt.Println("no finished jobs in the last 24 hours")
		return
	}
	fmt.Println(dim(listOpts{}.doneHead()))
	for _, r := range doneRows(&snapshot{acct: rows}, listOpts{}) {
		fmt.Println(r.text)
	}
}

func cmdFailed() {
	rows, err := loadAcct(false)
	must(err)
	s := &snapshot{acct: rows}
	var logs []acctEntry
	for _, j := range endedJobs(rows, func(e acctEntry) bool { return isFailState(e.State) }) {
		if needsLog(j.last) {
			logs = append(logs, j.last)
		}
	}
	lines, _, _ := failedRows(s, listOpts{width: screenWidth(), reasons: loadReasons(logs, rows)})
	if len(lines) == 0 {
		fmt.Println("no failed jobs in the last 24 hours")
	}
	for _, r := range lines {
		fmt.Println(r.text)
	}
}

func newestRunningID() string {
	out := runCmd(5*time.Second, "squeue", "--me", "-h", "-t", "R", "-o", "%i|%S")
	bestID, bestKey := "", ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "|", 2)
		key := ""
		if len(f) > 1 {
			key = f[1]
		}
		if bestID == "" || key > bestKey {
			bestID, bestKey = f[0], key
		}
	}
	return bestID
}

func newestTodayID() string {
	out := runCmd(5*time.Second, "sacct", "-S", "now-24hours", "-X", "-n", "-P", "--format=JobID,End")
	bestID, bestKey := "", ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "|", 2)
		key := ""
		if len(f) > 1 {
			key = f[1]
		}
		if bestID == "" || key > bestKey {
			bestID, bestKey = f[0], key
		}
	}
	return bestID
}

func cmdLog(id string) error {
	if id == "" {
		id = newestRunningID()
		if id == "" {
			id = newestTodayID()
		}
		if id == "" {
			return errors.New("no running or completed job in the last 24 hours")
		}
		fmt.Printf("%s%s%s\n", dim("newest job: "), id, resetIfColors())
	}
	f, err := cmdLogPath(id)
	if err != nil {
		return fmt.Errorf("no log found for %s; set SLURM_LOG_DIRS or LOG_DIRS in %s", id, configPath())
	}
	fmt.Println(dim(filepathBase(f)))
	tail, err := exec.LookPath("tail")
	if err != nil {
		return err
	}
	// Become tail, so that ending this command never leaves one behind.
	return syscall.Exec(tail, []string{"tail", "-n", "40", "-F", "--", f}, os.Environ())
}

func resetIfColors() string {
	if colorsOn {
		return ansiReset
	}
	return ""
}

func filepathBase(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i >= 0 {
		return p[i+1:]
	}
	return p
}

func whyOutput(id string) (string, error) {
	if id == "" {
		return "", errors.New("usage: slurm why <jobid>")
	}
	var b strings.Builder
	out := runCmd(5*time.Second, "squeue", "-h", "-j", id, "-o", "%i|%j|%T|%M|%l|%r|%S|%P")
	line := firstNonEmptyLine(out)
	if line == "" {
		acc := runCmd(5*time.Second, "sacct", "-j", id, "-X", "-n", "-P", "--format=JobID,JobName,State,ExitCode,Elapsed,End,Partition")
		line = firstNonEmptyLine(acc)
		if line == "" {
			return "", fmt.Errorf("no job %s", id)
		}
		f := strings.Split(line, "|")
		for len(f) < 7 {
			f = append(f, "")
		}
		jid, name, state, exitCode, elapsed, end, part := f[0], f[1], f[2], f[3], f[4], f[5], f[6]
		if sf := strings.Fields(state); len(sf) > 0 {
			state = sf[0]
		}
		if end == "" {
			end = "-"
		} else if idx := strings.IndexByte(end, 'T'); idx >= 0 {
			end = end[idx+1:]
		}
		fmt.Fprintf(&b, "%s  %s  %s  partition %s\n", jid, name, state, part)
		fmt.Fprintf(&b, "  exit     %s\n  elapsed  %s\n  ended    %s\n", exitCode, elapsed, end)
		return b.String(), nil
	}
	f := strings.Split(line, "|")
	for len(f) < 8 {
		f = append(f, "")
	}
	id, name, state, elapsed, limit, reason, start, part := f[0], f[1], f[2], f[3], f[4], f[5], f[6], f[7]
	fmt.Fprintf(&b, "%s  %s  %s  partition %s\n", id, name, state, part)
	fmt.Fprintf(&b, "  reason   %s\n", reason)
	if dep := depTarget(id); dep != "" {
		depID := strings.TrimSuffix(dep, "_*")
		dstate := firstNonEmptyLine(runCmd(5*time.Second, "squeue", "-h", "-j", depID, "-o", "%T"))
		if dstate == "" {
			dstate = firstNonEmptyLine(runCmd(5*time.Second, "sacct", "-j", depID, "-X", "-n", "-P", "--format=State"))
		}
		if dstate == "" {
			dstate = "unknown"
		}
		fmt.Fprintf(&b, "  waits on %s (%s)\n", dep, dstate)
	}
	if start != "N/A" && start != "Unknown" && start != "" {
		fmt.Fprintf(&b, "  start    %s\n", start)
	}
	fmt.Fprintf(&b, "  elapsed  %s / %s\n", elapsed, limit)
	return b.String(), nil
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			return strings.TrimRight(line, "\r")
		}
	}
	return ""
}

func ioOutput(id string) (string, error) {
	if id == "" {
		return "", errors.New("usage: slurm io <jobid>")
	}
	var b strings.Builder
	var name, state, elapsed, limit, node string
	out := runCmd(8*time.Second, "squeue", "-h", "-j", id, "-o", "%j|%T|%M|%l|%R")
	line := firstNonEmptyLine(out)
	if line != "" {
		f := strings.Split(line, "|")
		for len(f) < 5 {
			f = append(f, "")
		}
		name, state, elapsed, limit, node = f[0], f[1], f[2], f[3], f[4]
	} else {
		acc := runCmd(8*time.Second, "sacct", "-j", id, "-X", "-n", "-P", "--format=JobName,State,Elapsed,Timelimit,NodeList")
		line = firstNonEmptyLine(acc)
		if line == "" {
			return "", fmt.Errorf("no job %s", id)
		}
		f := strings.Split(line, "|")
		for len(f) < 5 {
			f = append(f, "")
		}
		name, state, elapsed, limit, node = f[0], f[1], f[2], f[3], f[4]
		if sf := strings.Fields(state); len(sf) > 0 {
			state = sf[0]
		}
	}
	fmt.Fprintf(&b, "%s  %s  %s  %s\n", id, name, state, node)
	fmt.Fprintf(&b, "  elapsed  %s / %s\n", elapsed, limit)

	ss := firstNonEmptyLine(runCmd(5*time.Second, "sstat", "-j", rawID(id)+".batch", "-n", "-P", "--format=MaxRSS,AveCPU"))
	if ss != "" {
		f := strings.Split(ss, "|")
		rss := ""
		cpu := ""
		if len(f) > 0 {
			rss = f[0]
		}
		if len(f) > 1 {
			cpu = f[1]
		}
		if rss != "" && rss != "0" {
			mem := hbytes(memKib(rss))
			if mem != "" {
				fmt.Fprintf(&b, "  mem      %s\n", mem)
			}
		}
		if elapsedSec(cpu) > 0 {
			fmt.Fprintf(&b, "  cpu      %s\n", cpu)
		}
	}
	if state == "RUNNING" {
		// Largest process of this job only; other jobs may share the node.
		probe := `pids=$(scontrol listpids "$SLURM_JOB_ID" | awk -v s="$SLURM_STEP_ID" 'NR>1 && $3!=s && $1>0 {print $1}' | paste -sd, -)
p=$(ps -p "$pids" -o pid=,rss= --sort=-rss | awk 'NR==1 {print $1}')
[ -n "$p" ] && awk '/^(rchar|wchar|syscr|syscw):/ {sub(":", "", $1); printf "%s=%s ", $1, $2}' "/proc/$p/io"`
		out := runCmd(20*time.Second, "srun", "--jobid="+rawID(id), "--overlap", "--ntasks=1", "--cpus-per-task=1", "bash", "-c", probe)
		line := firstNonEmptyLine(reverseLines(out))
		var rchar, wchar, syscr, syscw int64
		for _, kv := range strings.Fields(line) {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 {
				continue
			}
			v, _ := strconv.ParseInt(parts[1], 10, 64)
			switch parts[0] {
			case "rchar":
				rchar = v
			case "wchar":
				wchar = v
			case "syscr":
				syscr = v
			case "syscw":
				syscw = v
			}
		}
		_ = syscr
		if rchar > 0 || wchar > 0 {
			fmt.Fprintf(&b, "  io       read %s  write %s\n", hbytesB(rchar), hbytesB(wchar))
			if syscw > 0 {
				fmt.Fprintf(&b, "  writes   %d calls  avg %d B/call\n", syscw, wchar/syscw)
			}
		} else {
			fmt.Fprintf(&b, "  io       %s\n", yellow("(srun probe unavailable)"))
		}
	}
	if f, err := cmdLogPath(id); err == nil {
		if info, err := os.Stat(f); err == nil {
			size1 := info.Size()
			time.Sleep(3 * time.Second)
			size2 := size1
			if info2, err := os.Stat(f); err == nil {
				size2 = info2.Size()
			}
			rate := (size2 - size1) / 3
			if rate < 0 {
				rate = 0
			}
			fmt.Fprintf(&b, "  log      %s  %s  +%s/s\n", filepathBase(f), hbytesB(size2), hbytesB(rate))
		}
	}
	return b.String(), nil
}

func reverseLines(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return strings.Join(lines, "\n")
}

type sampleTask struct {
	cpu int64
	mem int64
}

// taskNames maps raw job IDs to the IDs squeue shows, e.g. 198639 -> 198637_6.
func taskNames(filter ...string) map[string]string {
	names := map[string]string{}
	args := append([]string{"-h", "-t", "R", "-o", "%A|%i"}, filter...)
	for _, line := range strings.Split(runCmd(8*time.Second, "squeue", args...), "\n") {
		if raw, shown, ok := strings.Cut(strings.TrimSpace(line), "|"); ok {
			names[raw] = shown
		}
	}
	return names
}

func sampleSstat(ids []string, names map[string]string) map[string]sampleTask {
	res := map[string]sampleTask{}
	out := runCmd(15*time.Second, "sstat", "-a", "-j", strings.Join(ids, ","), "-P", "-n", "--format=JobID,AveCPU,MaxRSS")
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "|")
		if len(f) < 3 || f[0] == "" {
			continue
		}
		cpu := elapsedSec(f[1])
		mem := memKib(f[2])
		jid := f[0]
		raw, step, _ := strings.Cut(jid, ".")
		if shown, ok := names[raw]; ok {
			jid = shown + "." + step
		}
		res[jid] = sampleTask{cpu: cpu, mem: mem}
	}
	return res
}

func cmdPs(want string, interval int) error {
	idSet := []string{}
	detail := false
	if want != "" && want != "all" {
		detail = true
		idSet = []string{want}
	} else {
		out, err := query(8*time.Second, "squeue", "--me", "-h", "-t", "R", "-o", "%i")
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			re := regexp.MustCompile(`_[0-9]+$`)
			base := re.ReplaceAllString(line, "")
			if !seen[base] {
				seen[base] = true
				idSet = append(idSet, base)
			}
		}
		if len(idSet) == 0 {
			return errors.New("no running jobs")
		}
	}
	filter := []string{"--me"}
	if detail {
		filter = []string{"-j", want}
	}
	names := taskNames(filter...)
	s0 := sampleSstat(idSet, names)
	time.Sleep(time.Duration(interval) * time.Second)
	s1 := sampleSstat(idSet, names)
	for jid, s := range s0 {
		if later, ok := s1[jid]; ok {
			s.mem = later.mem
			s0[jid] = s
		}
	}
	footer := dim(fmt.Sprintf("CORES is CPU-time growth over %ds. Slurm samples sstat every 30-60 s, so a shorter interval can read 0.00 for a busy task.", interval))

	var b strings.Builder
	if detail {
		line := firstNonEmptyLine(runCmd(5*time.Second, "squeue", "-h", "-j", want, "-o", "%j|%P|%L"))
		name, part, left := "?", "?", ""
		if line != "" {
			f := strings.Split(line, "|")
			for len(f) < 3 {
				f = append(f, "")
			}
			name, part, left = f[0], f[1], f[2]
		}
		_ = left
		keys := []string{}
		for jid := range s0 {
			if taskOf(jid, want) {
				keys = append(keys, jid)
			}
		}
		tasks, busy := 0, 0
		var total, memmax int64
		for _, jid := range keys {
			tasks++
			c0 := s0[jid].cpu
			if c1, ok := s1[jid]; ok && c1.cpu > c0 {
				busy++
				total += c1.cpu - c0
			}
			if s0[jid].mem > memmax {
				memmax = s0[jid].mem
			}
		}
		peak := hbytes(memmax)
		if peak == "" {
			peak = "-"
		}
		fmt.Fprintf(&b, "\n%s  %s  ·  %s  ·  %d tasks  ·  %.1f cores  ·  peak %s\n",
			green(want), name, part, tasks, float64(total)/float64(interval), peak)
		if tasks == 0 {
			fmt.Fprintf(&b, "  %s\n", yellow("no sstat data: the job ended or its step is not visible"))
			fmt.Print(b.String())
			return nil
		}
		fmt.Fprintf(&b, "  %-16s %10s %9s %8s\n", "TASK", "CPU TIME", "CORES", "MEM")
		sort.Slice(keys, func(i, j int) bool {
			taskNum := func(s string) int {
				if idx := strings.IndexByte(s, '_'); idx >= 0 {
					num, _, _ := strings.Cut(s[idx+1:], ".")
					n, _ := strconv.Atoi(num)
					return n
				}
				return 0
			}
			return taskNum(keys[i]) < taskNum(keys[j])
		})
		for _, jid := range keys {
			c0 := s0[jid]
			c1 := c0.cpu
			if v, ok := s1[jid]; ok {
				c1 = v.cpu
			}
			cores := float64(c1-c0.cpu) / float64(interval)
			plain := fmt.Sprintf("%9.2f", cores)
			colored := green(plain)
			if fmt.Sprintf("%.2f", cores) == "0.00" {
				colored = dim(plain)
			}
			fmt.Fprintf(&b, "  %-16s %10s %s %8s\n", jid, fmtSec(c0.cpu), colored, hbytes(c0.mem))
		}
		fmt.Fprintf(&b, "\n%s\n", footer)
		fmt.Print(b.String())
		return nil
	}

	fmt.Fprintf(&b, "\n%s  %s  ·  %ds sample\n", dim("RUNNING"), time.Now().Format("15:04"), interval)
	fmt.Fprintf(&b, "  %-8s %-16s %-9s %6s %5s %8s %8s\n", "JOBID", "NAME", "PARTITION", "TASKS", "BUSY", "PEAK", "CORES")
	queue := map[string]*jobGroup{}
	for _, g := range parseQueue(runCmd(8*time.Second, "squeue", "--me", "-h", "-t", "R", "-o", queueFormat)) {
		queue[g.Key] = g
	}
	for _, id := range idSet {
		name, part := "", "?"
		if g := queue[id]; g != nil {
			name, part = g.Name, g.Part
		}
		tasks, busy := 0, 0
		var total, memmax int64
		for jid, s := range s0 {
			if !taskOf(jid, id) {
				continue
			}
			tasks++
			if c1, ok := s1[jid]; ok && c1.cpu > s.cpu {
				busy++
				total += c1.cpu - s.cpu
			}
			if s.mem > memmax {
				memmax = s.mem
			}
		}
		if tasks == 0 && (name == "" || name == "?") {
			continue
		}
		peak := hbytes(memmax)
		if peak == "" {
			peak = "-"
		}
		if name == "" {
			name = "ended"
		}
		busyStr := fmt.Sprintf("%5d", busy)
		if busy == 0 {
			busyStr = red(busyStr)
		}
		fmt.Fprintf(&b, "  %-8s %-16s %-9s %6d %s %8s %8.1f\n",
			id, trunc(name, 16), part, tasks, busyStr, peak, float64(total)/float64(interval))
	}
	fmt.Fprintf(&b, "\n%s\n", footer)
	fmt.Print(b.String())
	return nil
}

func cmdEta(id string) error {
	if id == "" {
		return errors.New("usage: slurm eta <jobid>")
	}
	logFile, err := cmdLogPath(id)
	if err != nil {
		return fmt.Errorf("no log for %s", id)
	}
	f, err := os.Open(logFile)
	if err != nil {
		return fmt.Errorf("no log for %s", id)
	}
	defer f.Close()
	var cur, total int
	foundMarker := false
	firstChunkSet := false
	chunkStart, chunkEnd := 0, 0
	lastImg := 0
	markerRe := regexp.MustCompile(`\[\s*([0-9]+)/([0-9]+)\]`)
	imageRe := regexp.MustCompile(`Image ([0-9]+) done`)
	chunkRe := regexp.MustCompile(`chunk ([0-9]+)-([0-9]+)`)
	rd := bufio.NewReader(f)
	for {
		line, readErr := rd.ReadString('\n')
		if ms := markerRe.FindAllStringSubmatch(line, -1); len(ms) > 0 {
			m := ms[len(ms)-1]
			cur, _ = strconv.Atoi(m[1])
			total, _ = strconv.Atoi(m[2])
			foundMarker = true
		}
		if !firstChunkSet {
			if m := chunkRe.FindStringSubmatch(line); len(m) > 0 {
				chunkStart, _ = strconv.Atoi(m[1])
				chunkEnd, _ = strconv.Atoi(m[2])
				firstChunkSet = true
			}
		}
		if m := imageRe.FindStringSubmatch(line); len(m) > 0 {
			lastImg, _ = strconv.Atoi(m[1])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if !foundMarker {
		if !firstChunkSet {
			return fmt.Errorf("no progress marker in %s", filepathBase(logFile))
		}
		if lastImg == 0 {
			lastImg = chunkStart
		}
		cur = lastImg - chunkStart + 1
		total = chunkEnd - chunkStart + 1
	}
	state := firstNonEmptyLine(runCmd(5*time.Second, "squeue", "-h", "-j", id, "-o", "%T"))
	elapsed := firstNonEmptyLine(runCmd(5*time.Second, "squeue", "-h", "-j", id, "-o", "%M"))
	if state == "" {
		acc := firstNonEmptyLine(runCmd(5*time.Second, "sacct", "-j", id, "-X", "-n", "-P", "--format=State,Elapsed"))
		if acc != "" {
			f := strings.Split(acc, "|")
			state = ""
			if len(f) > 0 {
				if sf := strings.Fields(f[0]); len(sf) > 0 {
					state = sf[0]
				}
			}
			if len(f) > 1 {
				elapsed = f[1]
			}
		}
	}
	if elapsed == "" {
		elapsed = "0:00"
	}
	fmt.Printf("job %s  %s  progress %d/%d  elapsed %s\n", id, state, cur, total, elapsed)
	if cur >= total {
		if state == "COMPLETED" {
			fmt.Printf("  completed in %s\n", elapsed)
		} else {
			fmt.Printf("  progress complete; finalizing (save/cleanup)\n")
		}
		return nil
	}
	if cur <= 0 {
		return nil
	}
	secs := elapsedSec(elapsed)
	if secs <= 0 {
		return nil
	}
	fmt.Printf("  rate     %.2f items/min\n  eta      %s\n",
		float64(cur)/float64(secs)*60, fmtSec(int64(total-cur)*secs/int64(cur)))
	return nil
}

func cmdCancel(id string) error {
	if id == "" {
		return errors.New("usage: slurm k <jobid>")
	}
	cmd := exec.Command("scancel", id)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	fmt.Printf("cancelled %s\n", id)
	return nil
}

func cmdDirs() {
	dirs := cmdLogDirs()
	for _, d := range dirs {
		fmt.Printf("  %s\n", d)
	}
	if len(dirs) == 0 {
		fmt.Printf("  %s\n", dim(fmt.Sprintf("(none found; set SLURM_LOG_DIRS or LOG_DIRS in %s)", configPath())))
	}
	fmt.Printf("\n%s\n", dim("job logs come from scontrol StdOut first, then these directories."))
}

func cmdHelp() {
	fmt.Print(`slurm              dashboard: running, queued, recent failures
slurm q            queue, one line per job
slurm h [n]        last jobs of the last 24 hours, one line per array (default 15)
slurm c            completed jobs of the last 24 hours
slurm f            failed jobs of the last 24 hours, with the error from the log
slurm f <id>       every error of a job, with place, tasks and log
slurm t <id>       time per task and subject of an array, slowest first
slurm l [id]       follow the log of a job or array task
slurm w [sec]      live view with logs, array tasks and cancel (default 5 s)
slurm why <id>     why a job is pending, or how it ended
slurm ps [id] [s]  CPU cores in use and memory per task (default: all, 10 s)
slurm eff [id]     CPU and memory that jobs really used, and what to change
slurm io <id>      live memory, disk I/O, log growth
slurm eta <id>     progress and ETA from [n/N] in the log
slurm free         free nodes, and the limits of every partition
slurm dirs         which log directories are searched
slurm k <id>       cancel a job
slurm run ...      sbatch that remembers the command: slurm run --array=1-9 job.sh
slurm run           without arguments: put a job together step by step
slurm rerun <id>   run the failed tasks again; --mem=32G and the like change options
slurm check ...    look for reasons why a job must fail: slurm check job.sh args
slurm submit ...   slurm run, but only if slurm check finds no problem
slurm guide        explain partitions, limits and workflow to an agent
slurm wait <id>    block until jobs end, then say what failed and why
slurm shell ...    shell on a compute node, with srun options: slurm shell --mem=16G
slurm shell <id>   shell on the node of a running job
`)
}
