package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type jobGroup struct {
	Key, Name, Left, Mem, Reason, Node, Part string
	Elapsed, Cpus, FirstRaw, Range           string
	Total, Run                               int
	Arr                                      bool
}

type acctEntry struct {
	ID, Name, State, Elapsed, ExitCode string
}

func isFailState(state string) bool {
	for _, p := range []string{"FAILED", "TIMEOUT", "OUT_OF_MEMORY", "NODE_FAIL", "BOOT_FAIL", "DEADLINE"} {
		if strings.HasPrefix(state, p) {
			return true
		}
	}
	return false
}

func loadDashboardGroups() (order, running, queued []string, groups map[string]*jobGroup, runN, pendN, runCpus int, runMem int64, err error) {
	out, err := query(8*time.Second, "squeue", "--me", "-h", "-t", "R,PD", "-o", "%i|%j|%T|%M|%L|%m|%C|%r|%R|%P|%A")
	groups = map[string]*jobGroup{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "|")
		for len(f) < 11 {
			f = append(f, "")
		}
		id, name, state, elapsed, left, mem, cpus, reason, node, part := f[0], f[1], f[2], f[3], f[4], f[5], f[6], f[7], f[8], f[9]
		key := id
		if i := strings.IndexByte(id, '_'); i >= 0 {
			key = id[:i]
		}
		g := groups[key]
		if g == nil {
			g = &jobGroup{
				Key: key, Name: name, Left: left, Mem: mem, Reason: reason,
				Node: node, Part: part, Elapsed: elapsed, Cpus: cpus,
			}
			groups[key] = g
			order = append(order, key)
		}
		if strings.Contains(id, "_") {
			g.Arr = true
		}
		g.Total++
		if state == "RUNNING" {
			g.Run++
			runN++
			if n, err := strconv.Atoi(cpus); err == nil && n > 0 {
				runCpus += n
			}
			runMem += memKib(reqmem(mem))
			if g.FirstRaw == "" {
				g.FirstRaw = f[10]
				g.Elapsed = elapsed
				g.Cpus = cpus
			}
		} else {
			nPend := 1
			if i := strings.IndexByte(id, '['); i >= 0 {
				r := id[i+1:]
				if j := strings.IndexByte(r, ']'); j >= 0 {
					r = r[:j]
				}
				if j := strings.IndexByte(r, '%'); j >= 0 {
					r = r[:j]
				}
				nPend = parseRangeSize(r)
				if nPend < 1 {
					nPend = 1
				}
			}
			pendN += nPend
		}
	}
	for _, key := range order {
		g := groups[key]
		if g.Arr {
			g.Range = arrayInfo(key)
			if total := parseRangeSize(g.Range); total > 0 {
				g.Total = total
			}
		}
		if g.Run > 0 {
			running = append(running, key)
		} else {
			queued = append(queued, key)
		}
	}
	return
}

func loadAcct() (done, cancels, fails int, failRows []acctEntry, err error) {
	out, err := query(8*time.Second, "sacct", "-S", "today", "-X", "-n", "-P", "--format=JobID,JobName,State,Elapsed,ExitCode")
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "|")
		for len(f) < 5 {
			f = append(f, "")
		}
		e := acctEntry{ID: f[0], Name: f[1], State: f[2], Elapsed: f[3], ExitCode: f[4]}
		switch {
		case strings.HasPrefix(e.State, "COMPLETED"):
			done++
		case strings.HasPrefix(e.State, "CANCELLED"):
			if !strings.Contains(e.ID, "_") {
				cancels++
			}
		case isFailState(e.State):
			fails++
			failRows = append(failRows, e)
		}
	}
	return
}

func fsPaths() []string {
	raw := os.Getenv("FS_PATHS")
	if raw == "" {
		raw = configValue("FS_PATHS")
	}
	var paths []string
	if raw != "" {
		for _, p := range strings.Split(raw, ":") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if strings.HasPrefix(p, "~") {
				p = filepath.Join(os.Getenv("HOME"), strings.TrimPrefix(p, "~"))
			}
			if _, err := os.Stat(p); err == nil {
				paths = append(paths, p)
			}
		}
		return paths
	}
	if home := os.Getenv("HOME"); home != "" {
		if info, err := os.Stat(home); err == nil && info.IsDir() {
			paths = append(paths, home)
		}
	}
	return paths
}

func readDiskSectors(devs map[string]bool) (readSec, writeSec int64) {
	data, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		if !devs[f[2]] {
			continue
		}
		r, _ := strconv.ParseInt(f[5], 10, 64)
		w, _ := strconv.ParseInt(f[9], 10, 64)
		readSec += r
		writeSec += w
	}
	return
}

func ioRate() (string, bool) {
	if res, ok := cmdCache["ioRate"]; ok {
		return res.out, true
	}
	if _, err := os.Stat("/proc/diskstats"); err != nil {
		return "", false
	}
	entries, err := os.ReadDir("/sys/block")
	if err != nil || len(entries) == 0 {
		return "", false
	}
	devs := map[string]bool{}
	for _, e := range entries {
		devs[e.Name()] = true
	}
	r0, w0 := readDiskSectors(devs)
	time.Sleep(time.Second)
	r1, w1 := readDiskSectors(devs)
	dr := (r1 - r0) * 512
	dw := (w1 - w0) * 512
	if dr < 0 {
		dr = 0
	}
	if dw < 0 {
		dw = 0
	}
	rate := fmt.Sprintf("r %s/s w %s/s", hbytesB(dr), hbytesB(dw))
	if cmdCache != nil {
		cmdCache["ioRate"] = cmdResult{out: rate}
	}
	return rate, true
}

func fsLine() string {
	var parts []string
	seen := map[string]bool{}
	for _, p := range fsPaths() {
		out := runCmd(2*time.Second, "df", "-P", "-k", p)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) < 2 {
			continue
		}
		f := strings.Fields(lines[1])
		if len(f) < 6 {
			continue
		}
		fs := f[0]
		avail := f[3]
		capStr := f[4]
		mnt := f[5]
		if seen[mnt] {
			continue
		}
		seen[mnt] = true
		label := fs
		if strings.HasPrefix(fs, "/dev/") || len(fs) > 14 {
			label = mnt
		}
		pct, err := strconv.Atoi(strings.TrimSuffix(capStr, "%"))
		capColored := capStr
		if err == nil {
			switch {
			case pct >= 90:
				capColored = red(capStr)
			case pct >= 75:
				capColored = yellow(capStr)
			default:
				capColored = green(capStr)
			}
		}
		availK, _ := strconv.ParseInt(avail, 10, 64)
		free := hbytes(availK)
		if free == "" {
			free = "0K"
		}
		entry := label + " " + capColored + " (" + free + " free"
		inoOut := runCmd(2*time.Second, "df", "-P", "-i", p)
		inoLines := strings.Split(strings.TrimSpace(inoOut), "\n")
		if len(inoLines) >= 2 {
			inf := strings.Fields(inoLines[1])
			if len(inf) >= 5 && inf[4] != "-" {
				entry += ", ino " + inf[4]
			}
		}
		entry += ")"
		parts = append(parts, entry)
	}
	if len(parts) == 0 {
		return ""
	}
	line := dim("FS") + "  " + strings.Join(parts, " · ")
	if rate, ok := ioRate(); ok {
		line += " · io " + rate
	}
	return line
}

func progressBar(done, total int) string {
	const width = 8
	fill := 0
	if total > 0 {
		fill = done * width / total
	}
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < width; i++ {
		if i < fill {
			b.WriteByte('#')
		} else {
			b.WriteByte('.')
		}
	}
	b.WriteByte(']')
	return fmt.Sprintf("%s %d/%d", b.String(), done, total)
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func renderDashboard(selected string, paused, watch bool) (string, error) {
	_, running, queued, groups, runN, pendN, runCpus, runMem, queueErr := loadDashboardGroups()
	doneN, cancelN, failN, fails, acctErr := loadAcct()
	loadErr := errors.Join(queueErr, acctErr)
	var b strings.Builder
	now := time.Now().Format("15:04")

	b.WriteString(dim("SLURM"))
	if queueErr != nil {
		fmt.Fprintf(&b, "  %s  ·  %s", now, red("queue unknown"))
	} else {
		fmt.Fprintf(&b, "  %s  ·  %d running  %d queued", now, runN, pendN)
	}
	if doneN > 0 {
		fmt.Fprintf(&b, "  ·  %d done", doneN)
	}
	if failN > 0 {
		b.WriteString("  ·  " + red(fmt.Sprintf("%d failed", failN)))
	}
	if cancelN > 0 {
		b.WriteString("  ·  " + yellow(fmt.Sprintf("%d cancelled", cancelN)))
	}
	b.WriteByte('\n')
	if loadErr != nil {
		b.WriteString(red(loadErr.Error()) + "\n")
	}
	if line := fsLine(); line != "" {
		b.WriteString(line + "\n")
	}
	if runN > 0 {
		fmt.Fprintf(&b, "%s  %d tasks · %d cpus · %s RAM reserved\n", dim("REQ"), runN, runCpus, hbytes(runMem))
	}

	if len(running) > 0 {
		b.WriteString("\n" + dim("RUNNING") + "\n")
		fmt.Fprintf(&b, "  %-8s %-15s %-10s %8s %8s  %-9s %-6s %s\n", "JOBID", "NAME", "PARTITION", "ELAPSED", "LEFT", "MEM", "CPU", "DETAIL")
		for _, key := range running {
			g := groups[key]
			mark := "  "
			if selected != "" && selected == key {
				mark = yellow("> ")
			}
			mem := reqmem(g.Mem)
			usage, cpu := jobUsage(g.FirstRaw, g.Elapsed, g.Cpus)
			if usage == "" {
				usage = "?"
			}
			memVal := usage + "/" + mem
			cpuField := fmt.Sprintf("%-6s", cpu)
			if cpu != "" {
				if v, err := strconv.ParseFloat(strings.SplitN(cpu, "/", 2)[0], 64); err == nil {
					switch {
					case v < 0.05:
						cpuField = red(cpuField)
					case v < 0.4:
						cpuField = yellow(cpuField)
					default:
						cpuField = green(cpuField)
					}
				}
			}
			if g.Total > 1 {
				doneTasks := arrayDone(key)
				if g.Total < doneTasks+g.Run {
					g.Total = doneTasks + g.Run
				}
				bar := progressBar(doneTasks, g.Total)
				label := g.Name
				if g.Range != "" {
					label += "[" + strings.SplitN(g.Range, "%", 2)[0] + "]"
				}
				fmt.Fprintf(&b, "%s%-8s %-15s %-10s %8s %8s  %-9s %s %s · %d run\n",
					mark, key, trunc(label, 15), g.Part, g.Elapsed, g.Left, memVal, cpuField, green(bar), g.Run)
			} else {
				fmt.Fprintf(&b, "%s%-8s %-15s %-10s %8s %8s  %-9s %s %s\n",
					mark, key, trunc(g.Name, 15), g.Part, g.Elapsed, g.Left, memVal, cpuField, g.Node)
			}
		}
	}

	if len(queued) > 0 {
		b.WriteString("\n" + dim("QUEUED") + "\n")
		fmt.Fprintf(&b, "  %-8s %-18s %-9s %8s  %s\n", "JOBID", "NAME", "PARTITION", "MEM", "WAITING")
		for _, key := range queued {
			g := groups[key]
			mark := "  "
			if selected != "" && selected == key {
				mark = yellow("> ")
			}
			label := g.Name
			if g.Total > 1 && g.Range != "" {
				label += "[" + strings.SplitN(g.Range, "%", 2)[0] + "]"
			}
			reason := g.Reason
			if dep := depTarget(key); dep != "" {
				reason = "after " + strings.TrimSuffix(dep, "_*")
				if strings.Contains(dep, "_") {
					reason += " (all tasks)"
				}
			}
			fmt.Fprintf(&b, "%s%-8s %-18s %-9s %8s  %s\n",
				mark, key, trunc(label, 18), g.Part, reqmem(g.Mem), reason)
		}
	}

	if failN > 0 {
		show := envInt("FAIL_SHOW", 5)
		if show == 0 {
			show = 5
		}
		start := 0
		if failN > show {
			start = failN - show
		}
		fmt.Fprintf(&b, "\n%s (%d)\n", dim("FAILED TODAY"), failN)
		for _, e := range fails[start:] {
			mark := "  "
			if selected != "" && selected == e.ID {
				mark = yellow("> ")
			}
			st := strings.Fields(e.State)
			state := ""
			if len(st) > 0 {
				state = st[0]
			}
			stateField := red(fmt.Sprintf("%-10s", state))
			if e.ExitCode == "" {
				e.ExitCode = "?"
			}
			fmt.Fprintf(&b, "%s%-10s %-18s %s %-9s exit %s\n",
				mark, e.ID, trunc(e.Name, 18), stateField, e.Elapsed, e.ExitCode)
		}
		if failN > show {
			fmt.Fprintf(&b, "  %s... %d more: slurm h%s\n", dim(""), failN-show, "")
		}
	}

	if watch {
		if paused {
			b.WriteString("\n" + dim(" q quit  r refresh  p resume  j/k move  l log  i io  y why  ") + yellow("PAUSED") + "\n")
		} else {
			b.WriteString("\n" + dim(" q quit  r refresh  p pause  j/k move  l log  i io  y why ") + "\n")
		}
	} else {
		b.WriteString("\n" + dim(" slurm l  follow log   slurm w  watch   slurm h  history ") + "\n")
	}
	return b.String(), loadErr
}

func cmdKeys() {
	for _, k := range watchKeys() {
		fmt.Println(k)
	}
}

func cmdDashboard() {
	out, err := renderDashboard("", false, false)
	fmt.Print(out)
	if err != nil {
		os.Exit(1)
	}
}
