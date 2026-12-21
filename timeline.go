package main

import (
	"bufio"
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

// A job started through this program watches itself: a small process inside
// the job notes what the others do, and slurm eff shows it as a timeline.

// sample is what happened since the sample before it.
type sample struct {
	T     float64  `json:"t"`              // seconds since the job started
	Cpu   float64  `json:"cpu"`            // CPU seconds
	Wait  bool     `json:"wait,omitempty"` // a process waited for a disk
	RSS   int64    `json:"rss,omitempty"`  // KiB
	Prog  string   `json:"prog,omitempty"`
	Packs []string `json:"packs,omitempty"` // Python packages with libraries that were loaded
	Log   string   `json:"log,omitempty"`   // last line, when it changed
}

func timelinePath(id string) string {
	key, task, array := strings.Cut(id, "_")
	if !array {
		task = "job"
	}
	return filepath.Join(filepath.Dir(filepath.Dir(submissionPath(key))), "timelines", key, task+".jsonl")
}

// watched adds the watcher to the environment of a job. Bash runs the file
// named by BASH_ENV before a script. The process belongs to no shell, so a
// "wait" in the script does not wait for it, and it ends with the script.
func watched(env []string) []string {
	if slices.Contains(env, "SLURM_TIMELINE=off") {
		return env
	}
	path := filepath.Join(filepath.Dir(filepath.Dir(submissionPath("x"))), "watch.sh")
	self := strings.TrimSuffix(thisProgram().path, " (deleted)") // replaced while it ran
	text := `if [ -n "${SLURM_WATCH_NEXT:-}" ]; then
	export BASH_ENV=$SLURM_WATCH_NEXT
	unset SLURM_WATCH_NEXT
	. "$BASH_ENV"
else
	unset BASH_ENV
fi
` + "[ -z \"${SLURM_JOB_ID:-}\" ] || (GOMAXPROCS=1 " + shellQuote(self) + " sample $$ </dev/null >/dev/null 2>&1 &)\n:\n"
	if old, err := os.ReadFile(path); err != nil || string(old) != text {
		if os.MkdirAll(filepath.Dir(path), 0o700) != nil || os.WriteFile(path+".tmp", []byte(text), 0o600) != nil || os.Rename(path+".tmp", path) != nil {
			return env
		}
	}
	var out []string
	for _, kv := range env {
		if own, ok := strings.CutPrefix(kv, "BASH_ENV="); ok { // such as the module system's
			if own != "" && own != path {
				out = append(out, "SLURM_WATCH_NEXT="+own)
			}
			continue
		}
		out = append(out, kv)
	}
	return append(out, "BASH_ENV="+path)
}

const cgroups = "/sys/fs/cgroup"

// cgroupOf returns the folder of the job in a cgroup v1 hierarchy.
func cgroupOf(pid, controller string) string {
	data, _ := os.ReadFile("/proc/" + pid + "/cgroup")
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.SplitN(line, ":", 3)
		if len(f) == 3 && slices.Contains(strings.Split(f[1], ","), controller) {
			if at := strings.Index(f[2], "/step_"); at > 0 {
				return filepath.Join(cgroups, controller, f[2][:at])
			}
		}
	}
	return ""
}

func readNumber(path string) float64 {
	data, _ := os.ReadFile(path)
	n, _ := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	return n
}

type procStat struct {
	state string
	ticks int64
	start string
	rss   int64 // pages
}

func readStat(pid string) (p procStat, ok bool) {
	data, err := os.ReadFile("/proc/" + pid + "/stat")
	_, rest, found := strings.Cut(string(data), ") ")
	f := strings.Fields(rest)
	if err != nil || !found || len(f) < 22 {
		return p, false
	}
	user, _ := strconv.ParseInt(f[11], 10, 64)
	sys, _ := strconv.ParseInt(f[12], 10, 64)
	p.rss, _ = strconv.ParseInt(f[21], 10, 64)
	p.state, p.ticks, p.start = f[0], user+sys, f[19]
	return p, true
}

// threadWaits looks at the threads of a process, whose state is that of its
// first one only.
func threadWaits(pid string) bool {
	threads, _ := filepath.Glob("/proc/" + pid + "/task/*")
	for _, t := range threads[:min(64, len(threads))] {
		if st, ok := readStat(pid + "/task/" + filepath.Base(t)); ok && st.state == "D" {
			return true
		}
	}
	return false
}

var packageRe = regexp.MustCompile(`site-packages/([A-Za-z][A-Za-z0-9_]*)`)

// progName shortens a command line: python -m analysis decoding.
func progName(pid string) string {
	data, _ := os.ReadFile("/proc/" + pid + "/cmdline")
	words := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
	if len(words) == 0 || words[0] == "" {
		return ""
	}
	for i := range words {
		if strings.HasPrefix(words[i], "/") {
			words[i] = filepath.Base(words[i])
		}
	}
	return trunc(plainLine(strings.Join(words[:min(4, len(words))], " ")), 60)
}

// cmdSample watches the job of the shell pid until that ends. It takes about
// a hundred samples while the time doubles, so long jobs stay small.
func cmdSample(pid string) error {
	id := os.Getenv("SLURM_JOB_ID")
	if array := os.Getenv("SLURM_ARRAY_JOB_ID"); array != "" {
		id = array + "_" + os.Getenv("SLURM_ARRAY_TASK_ID")
	}
	shell, ok := readStat(pid)
	procs, cpu := cgroupOf(pid, "freezer"), cgroupOf(pid, "cpuacct")
	if !ok || !allDigits(pid) || strings.Trim(id, "0123456789_") != "" || id == "" || procs == "" || cpu == "" {
		return fmt.Errorf("sample works only inside a job")
	}
	path := timelinePath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()

	up, _ := os.ReadFile("/proc/uptime")
	uptime, _ := strconv.ParseFloat(strings.Fields(string(up) + " 0")[0], 64)
	born, _ := strconv.ParseFloat(shell.start, 64)
	began := time.Now().Add(-time.Duration((uptime - born/100) * float64(time.Second)))

	self := strconv.Itoa(os.Getpid())
	logPath, _ := os.Readlink("/proc/" + pid + "/fd/1")
	logSize, lastLine, used := int64(-1), "", 0.0
	ticks := map[string]int64{}
	known := map[string]bool{}
	for {
		s := sample{T: time.Since(began).Seconds()}
		total := readNumber(filepath.Join(cpu, "cpuacct.usage")) / 1e9
		s.Cpu, used = max(0, total-used), total
		main, most := "", int64(-1)
		lists, _ := filepath.Glob(filepath.Join(procs, "step_*", "cgroup.procs"))
		for _, list := range lists {
			data, _ := os.ReadFile(list)
			for _, p := range strings.Fields(string(data)) {
				st, ok := readStat(p)
				if !ok || p == self {
					continue
				}
				spent := st.ticks - ticks[p]
				ticks[p] = st.ticks
				s.RSS += st.rss * int64(os.Getpagesize()) / 1024
				waits := st.state == "D" || threadWaits(p)
				s.Wait = s.Wait || waits
				if waits {
					spent += 1 << 20 // name what the job waits for
				}
				if p != pid && spent >= most || main == "" {
					main, most = p, spent
				}
			}
		}
		if main != "" {
			s.Prog = progName(main)
			if strings.Contains(s.Prog, "python") {
				maps, _ := os.ReadFile("/proc/" + main + "/maps")
				for _, m := range packageRe.FindAllStringSubmatch(string(maps), -1) {
					if name := strings.TrimSuffix(m[1], "_libs"); !known[name] {
						known[name] = true
						s.Packs = append(s.Packs, name)
					}
				}
			}
		}
		if info, err := os.Stat(logPath); err == nil && info.Mode().IsRegular() && info.Size() != logSize {
			logSize = info.Size()
			if lines, err := tailLines(logPath, 4096); err == nil {
				for i := len(lines) - 1; i >= 0; i-- {
					if line := strings.TrimSpace(lines[i]); line != "" {
						if line = trunc(line, 120); line != lastLine {
							s.Log, lastLine = line, line
						}
						break
					}
				}
			}
		}
		if err := json.NewEncoder(out).Encode(s); err != nil {
			return err
		}
		next := time.Now().Add(max(time.Second, time.Since(began)/100))
		for time.Now().Before(next) {
			time.Sleep(min(time.Second, time.Until(next)))
			if now, ok := readStat(pid); !ok || now.start != shell.start || now.state == "Z" {
				return nil
			}
		}
	}
}

func loadTimeline(id string) []sample {
	f, err := os.Open(timelinePath(id))
	if err != nil {
		return nil
	}
	defer f.Close()
	var all []sample
	for r := bufio.NewScanner(f); r.Scan(); {
		var s sample
		if json.Unmarshal(r.Bytes(), &s) == nil {
			all = append(all, s)
		}
	}
	return all
}

// phase is a part of a job in which it did one kind of thing.
type phase struct {
	from, to, cpu, wait float64
	progs               map[string]float64
	packs               []string
	log                 string // last line when the phase began
	kind                string
}

func (p *phase) busy() float64 { return p.cpu / max(0.01, p.to-p.from) }

func (p *phase) join(q *phase) {
	if q.from < p.from {
		p.from, p.log = q.from, q.log
		p.packs = append(slices.Clone(q.packs), p.packs...)
	} else {
		p.to = q.to
		p.packs = append(p.packs, q.packs...)
	}
	p.cpu, p.wait = p.cpu+q.cpu, p.wait+q.wait
	for name, t := range q.progs {
		p.progs[name] += t
	}
}

const mostPhases = 12

// phasesOf cuts a timeline where the log goes on or the kind of work changes.
// Phases too short to matter join the neighbour that is more like them.
func phasesOf(all []sample) []*phase {
	var out []*phase
	before, log := 0.0, ""
	for _, s := range all {
		d := s.T - before
		if d <= 0 {
			continue
		}
		p := &phase{from: before, to: s.T, cpu: s.Cpu, progs: map[string]float64{s.Prog: d}, packs: s.Packs, log: log}
		kind := "work"
		if s.Wait && s.Cpu < d/2 {
			p.wait, kind = d, "wait"
		}
		p.kind = kind + numberRe.ReplaceAllString(log, "N")
		if n := len(out); n > 0 && out[n-1].kind == p.kind {
			out[n-1].join(p)
		} else {
			out = append(out, p)
		}
		before = s.T
		if s.Log != "" {
			log = s.Log
		}
	}
	for len(out) > 1 {
		least := 0
		for i, p := range out {
			if p.to-p.from < out[least].to-out[least].from {
				least = i
			}
		}
		p := out[least]
		if len(out) <= mostPhases && p.to-p.from >= 0.03*before {
			break
		}
		at := least - 1
		if least == 0 || least+1 < len(out) && abs(out[least+1].busy()-p.busy()) < abs(out[least-1].busy()-p.busy()) {
			at = least + 1
		}
		out[at].join(p)
		out = slices.Delete(out, least, least+1)
		for i := len(out) - 1; i > 0; i-- { // the short one stood between two alike
			if out[i].kind == out[i-1].kind {
				out[i-1].join(out[i])
				out = slices.Delete(out, i, i+1)
			}
		}
	}
	return out
}

func abs(v float64) float64 { return max(v, -v) }

// timelineText prints the phases, and sums up the time spent waiting.
func timelineText(id string, all []sample) string {
	phases := phasesOf(all)
	if len(phases) == 0 {
		return ""
	}
	var b strings.Builder
	waited, total := 0.0, phases[len(phases)-1].to
	for _, p := range phases {
		waited += p.wait
	}
	fmt.Fprintf(&b, "timeline of %s: waited for files %s of %s\n", id, fmtSec(int64(waited)), fmtSec(int64(total)))
	fmt.Fprintf(&b, "%8s %8s %5s  %s\n", "START", "LENGTH", "CPU", "WHAT")
	last := ""
	for _, p := range phases {
		what := "computes"
		if share := p.wait / (p.to - p.from); share > 0.5 {
			what = "waits for files"
		} else if p.busy() < 0.5 {
			what = "mostly idle"
		} else if share > 0.15 {
			what = "computes, " + percent(share) + " waiting for files"
		}
		prog, most := "", 0.0
		for name, t := range p.progs {
			if t > most {
				prog, most = name, t
			}
		}
		what += ": " + prog
		if n := len(p.packs); n > 0 {
			const show = 6
			what += ", loads " + strings.Join(p.packs[:min(n, show)], ", ")
			if n > show {
				what += fmt.Sprintf(" and %d more packages", n-show)
			}
		}
		fmt.Fprintf(&b, "%8s %8s %5s  %s\n", fmtSec(int64(p.from)), fmtSec(int64(p.to-p.from)), percent(p.busy()), what)
		if p.log != "" && p.log != last {
			fmt.Fprintf(&b, "%25s%s\n", "log: ", p.log)
			last = p.log
		}
	}
	return b.String()
}
