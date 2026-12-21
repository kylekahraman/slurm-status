package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

const (
	ansiRed   = "\x1b[31m"
	ansiGreen = "\x1b[32m"
	ansiYel   = "\x1b[33m"
	ansiDim   = "\x1b[2m"
	ansiReset = "\x1b[0m"
)

var colorsOn bool

func initColors(watch bool) {
	if os.Getenv("NO_COLOR") != "" {
		colorsOn = false
		return
	}
	colorsOn = watch || term.IsTerminal(int(os.Stdout.Fd()))
}

func color(code, s string) string {
	if !colorsOn || s == "" {
		return s
	}
	return code + s + ansiReset
}

func dim(s string) string    { return color(ansiDim, s) }
func red(s string) string    { return color(ansiRed, s) }
func green(s string) string  { return color(ansiGreen, s) }
func yellow(s string) string { return color(ansiYel, s) }

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "slurm: "+format+"\n", a...)
	os.Exit(1)
}

func configPath() string {
	if p := os.Getenv("SLURM_STATUS_CONFIG"); p != "" {
		return p
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "slurm-status", "config")
	}
	return filepath.Join(os.Getenv("HOME"), ".config", "slurm-status", "config")
}

func configValue(key string) string {
	data, err := os.ReadFile(configPath())
	if err != nil {
		return ""
	}
	value := ""
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, key) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, key))
		if !strings.HasPrefix(rest, "=") {
			continue
		}
		value = strings.TrimSpace(strings.TrimPrefix(rest, "="))
	}
	value = strings.Trim(value, "\"")
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "~") {
		value = filepath.Join(os.Getenv("HOME"), strings.TrimPrefix(value, "~"))
	}
	return value
}

func envInt(name string, fallback int) int {
	raw := os.Getenv(name)
	if raw == "" {
		raw = configValue(name)
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return fallback
	}
	return n
}

type cmdResult struct {
	out string
	err error
}

// cmdCache keeps command results between watch keypresses, so moving the
// selection does not query the controller again. It is nil outside watch.
var cmdCache map[string]cmdResult

func runCmd(timeout time.Duration, name string, args ...string) string {
	out, _ := query(timeout, name, args...)
	return out
}

// query is runCmd for callers that must tell an empty answer from a failure.
func query(timeout time.Duration, name string, args ...string) (string, error) {
	key := name + "\x00" + strings.Join(args, "\x00")
	if res, ok := cmdCache[key]; ok {
		return res.out, res.err
	}
	out, err := execCmd(timeout, name, args...)
	if cmdCache != nil {
		cmdCache[key] = cmdResult{out, err}
	}
	return out, err
}

func execCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx := context.Background()
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		err = fmt.Errorf("%s: no answer within %s", name, timeout)
	} else if ee, ok := err.(*exec.ExitError); ok {
		msg := firstNonEmptyLine(string(ee.Stderr))
		if msg == "" {
			msg = ee.Error()
		}
		err = fmt.Errorf("%s: %s", name, msg)
	}
	return string(out), err
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimRight(s, " \t\r")
}

func trimSpaceLine(s string) string {
	s = firstLine(s)
	return strings.TrimSpace(s)
}

func hbytes(kib int64) string {
	if kib >= 1073741824 {
		return fmt.Sprintf("%d.%dT", kib/1073741824, (kib%1073741824)*10/1073741824)
	}
	if kib >= 1048576 {
		return fmt.Sprintf("%d.%dG", kib/1048576, (kib%1048576)*10/1048576)
	}
	if kib >= 1024 {
		return fmt.Sprintf("%dM", kib/1024)
	}
	if kib > 0 {
		return fmt.Sprintf("%dK", kib)
	}
	return ""
}

func hbytesB(b int64) string {
	if b >= 1073741824 {
		return fmt.Sprintf("%d.%dG", b/1073741824, (b%1073741824)*10/1073741824)
	}
	if b >= 1048576 {
		return fmt.Sprintf("%d.%dM", b/1048576, (b%1048576)*10/1048576)
	}
	if b >= 1024 {
		return fmt.Sprintf("%dK", b/1024)
	}
	return fmt.Sprintf("%dB", b)
}

func reqmem(m string) string {
	return strings.TrimRight(m, "nc")
}

func memKib(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	mult := float64(1)
	last := s[len(s)-1]
	switch last {
	case 'K':
		mult = 1
	case 'M', 'm':
		mult = 1024
	case 'G', 'g':
		mult = 1048576
	case 'T', 't':
		mult = 1073741824
	default:
		last = 0
	}
	numPart := s
	if last != 0 {
		numPart = s[:len(s)-1]
	}
	numPart = strings.TrimSpace(numPart)
	n := float64(0)
	for i := 0; i < len(numPart); i++ {
		c := numPart[i]
		if (c < '0' || c > '9') && c != '.' {
			numPart = numPart[:i]
			break
		}
	}
	n, err := strconv.ParseFloat(numPart, 64)
	if err != nil {
		return 0
	}
	return int64(n * mult)
}

func elapsedSec(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0
	}
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	days := int64(0)
	if i := strings.IndexByte(s, '-'); i >= 0 {
		days, _ = strconv.ParseInt(s[:i], 10, 64)
		if days > 36500 {
			return 0 // sstat prints an "unset" counter as billions of days while a job ends
		}
		s = s[i+1:]
	}
	parts := strings.Split(s, ":")
	if len(parts) == 1 {
		// plain seconds or CPU time like "123"
		v, _ := strconv.ParseInt(parts[0], 10, 64)
		return v
	}
	var h, m, sec int64
	if len(parts) >= 3 {
		h, _ = strconv.ParseInt(parts[0], 10, 64)
		m, _ = strconv.ParseInt(parts[1], 10, 64)
		sec, _ = strconv.ParseInt(parts[2], 10, 64)
	} else {
		m, _ = strconv.ParseInt(parts[0], 10, 64)
		sec, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	return days*86400 + h*3600 + m*60 + sec
}

func fmtSec(sec int64) string {
	if sec >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", sec/3600, (sec%3600)/60, sec%60)
	}
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

func cmdLogDirs() []string {
	raw := os.Getenv("SLURM_LOG_DIRS")
	if raw == "" {
		raw = configValue("LOG_DIRS")
	}
	if raw == "" {
		exe, _ := os.Executable()
		dir := filepath.Dir(exe)
		repo := filepath.Dir(dir)
		cwd, _ := os.Getwd()
		raw = strings.Join([]string{
			filepath.Join(cwd, "logs"),
			filepath.Join(cwd, "output", "logs"),
			filepath.Join(cwd, "cluster", "slurm", "logs"),
			filepath.Join(repo, "output", "logs", "*"),
			filepath.Join(repo, "output", "logs"),
			filepath.Join(repo, "cluster", "slurm", "logs"),
		}, ":")
	}
	seen := map[string]bool{}
	var dirs []string
	for _, entry := range strings.Split(raw, ":") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, "~") {
			entry = filepath.Join(os.Getenv("HOME"), strings.TrimPrefix(entry, "~"))
		}
		matches := []string{entry}
		if strings.ContainsAny(entry, "*?[") {
			matches, _ = filepath.Glob(entry)
		}
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil || !info.IsDir() {
				continue
			}
			if !seen[m] {
				seen[m] = true
				dirs = append(dirs, m)
			}
		}
	}
	return dirs
}

func cmdLogPath(id string) (string, error) {
	if id == "" {
		return "", errors.New("no job id")
	}
	var fallback string
	show := runCmd(5*time.Second, "scontrol", "show", "job", id)
	tokens := strings.Fields(show)
	findToken := func(prefix string) string {
		for _, tok := range tokens {
			if strings.HasPrefix(tok, prefix) {
				return strings.TrimPrefix(tok, prefix)
			}
		}
		return ""
	}
	for _, key := range []string{"StdOut", "StdErr"} {
		value := findToken(key + "=")
		if value != "" {
			if info, err := os.Stat(value); err == nil && info.Mode().IsRegular() {
				return value, nil
			}
			if fallback == "" {
				fallback = value
			}
		}
	}
	if fallback != "" && strings.Contains(fallback, "%") {
		arrayID := findToken("ArrayJobId=")
		name := findToken("JobName=")
		base, task, isTask := strings.Cut(id, "_")
		if !isTask {
			task = "*"
		}
		if arrayID == "" {
			arrayID = base
		}
		p := fallback
		p = strings.ReplaceAll(p, "%A", arrayID)
		p = strings.ReplaceAll(p, "%j", arrayID)
		p = strings.ReplaceAll(p, "%x", name)
		p = strings.ReplaceAll(p, "%a", task)
		if newestMatch(p) != "" {
			return newestMatch(p), nil
		}
	}
	for _, dir := range cmdLogDirs() {
		if f := newestMatch(filepath.Join(dir, "*"+id+"*.out")); f != "" {
			return f, nil
		}
	}
	return "", errors.New("no log found for " + id)
}

func newestMatch(pattern string) string {
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return ""
	}
	best := ""
	var bestTime time.Time
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil || info.IsDir() {
			continue
		}
		if best == "" || info.ModTime().After(bestTime) {
			best = m
			bestTime = info.ModTime()
		}
	}
	return best
}

func numericField(s string, idx int, sep byte) string {
	parts := strings.Split(s, string(sep))
	if idx < len(parts) {
		return parts[idx]
	}
	return ""
}

func parseRangeSize(spec string) int {
	if i := strings.IndexByte(spec, '%'); i >= 0 {
		spec = spec[:i]
	}
	total := 0
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if i := strings.IndexByte(part, '-'); i >= 0 {
			a, _ := strconv.Atoi(part[:i])
			b, _ := strconv.Atoi(part[i+1:])
			if b >= a {
				total += b - a + 1
			}
		} else {
			total++
		}
	}
	return total
}

func arrayInfo(id string) string {
	out := runCmd(5*time.Second, "scontrol", "show", "job", id)
	for _, tok := range strings.Fields(out) {
		if strings.HasPrefix(tok, "ArrayTaskId=") {
			v := strings.TrimPrefix(tok, "ArrayTaskId=")
			if strings.ContainsAny(v, "-%,") {
				return v
			}
		}
	}
	return ""
}

func depTarget(id string) string {
	out := runCmd(5*time.Second, "scontrol", "show", "job", id)
	for _, tok := range strings.Fields(out) {
		if strings.HasPrefix(tok, "Dependency=") {
			v := strings.TrimPrefix(tok, "Dependency=")
			if i := strings.IndexByte(v, ':'); i >= 0 {
				v = v[i+1:]
			}
			var b strings.Builder
			for i := 0; i < len(v); i++ {
				c := v[i]
				if (c >= '0' && c <= '9') || c == '_' || c == '*' {
					b.WriteByte(c)
				} else {
					break
				}
			}
			return b.String()
		}
	}
	return ""
}

func arrayDone(id string) int {
	out := runCmd(5*time.Second, "sacct", "-j", id, "-X", "-n", "-P", "--format=JobID,State")
	n := 0
	prefix := id + "_"
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 2 {
			continue
		}
		jid := parts[0]
		state := parts[1]
		if strings.HasPrefix(jid, prefix) && len(jid) > len(prefix) && allDigits(jid[len(prefix):]) && strings.HasPrefix(state, "COMPLETED") {
			n++
		}
	}
	return n
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// rawID returns the plain job ID of an array task. sstat and srun --jobid
// know tasks only by that number, not by the 123_4 form.
func rawID(id string) string {
	if !strings.Contains(id, "_") {
		return id
	}
	if raw := firstNonEmptyLine(runCmd(5*time.Second, "squeue", "-h", "-j", id, "-o", "%A")); raw != "" {
		return raw
	}
	return id
}

func jobUsage(id, elapsed, cpus string) (mem string, cpu string) {
	cpuCount, err := strconv.Atoi(cpus)
	if err != nil || cpuCount <= 0 {
		cpuCount = 1
	}
	es := elapsedSec(elapsed)
	out := runCmd(5*time.Second, "sstat", "-j", id+".batch", "-n", "-P", "--format=AveCPU,MaxRSS")
	var sum, n int64
	var maxMem int64
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		t := ""
		rss := ""
		if len(parts) > 0 {
			t = strings.TrimSpace(parts[0])
		}
		if len(parts) > 1 {
			rss = strings.TrimSpace(parts[1])
		}
		if t != "" && t != "0" {
			sum += elapsedSec(t)
			n++
		}
		if rss != "" && rss != "0" {
			if mk := memKib(rss); mk > maxMem {
				maxMem = mk
			}
		}
	}
	if maxMem > 0 {
		mem = hbytes(maxMem)
	}
	if n > 0 && es > 0 {
		cpu = fmt.Sprintf("%.1f/%d", float64(sum)/float64(n)/float64(es), cpuCount)
	}
	return mem, cpu
}

func taskOf(task, job string) bool {
	return task == job || strings.HasPrefix(task, job+".") || strings.HasPrefix(task, job+"_")
}

func argOr(args []string, i int, fallback string) string {
	if i < len(args) {
		return args[i]
	}
	return fallback
}

func must(err error) {
	if err == nil {
		return
	}
	if ee, ok := err.(*exec.ExitError); ok {
		os.Exit(ee.ExitCode())
	}
	die("%s", err.Error())
}

func main() {
	initColors(false)
	args := os.Args[1:]
	if len(args) == 0 {
		cmdDashboard()
		return
	}
	switch args[0] {
	case "status", "dash":
		cmdDashboard()
	case "__keys":
		cmdKeys()
	case "q", "queue":
		cmdQueue()
	case "h", "hist", "history":
		n := 15
		if len(args) > 1 {
			v, err := strconv.Atoi(args[1])
			if err != nil || v <= 0 {
				die("usage: slurm h [n]")
			}
			n = v
		}
		cmdHistory(n)
	case "l", "log", "logs":
		must(cmdLog(argOr(args, 1, "")))
	case "w", "watch":
		sec := 5
		if len(args) > 1 {
			v, err := strconv.Atoi(args[1])
			if err != nil || v <= 0 {
				die("usage: slurm w [seconds]")
			}
			sec = v
		}
		must(cmdWatch(sec))
	case "why":
		out, err := whyOutput(argOr(args, 1, ""))
		must(err)
		fmt.Print(out)
	case "ps", "p", "top":
		want := argOr(args, 1, "")
		interval := 10
		if len(args) > 2 {
			v, err := strconv.Atoi(args[2])
			if err != nil || v <= 0 {
				die("usage: slurm ps [jobid] [seconds]")
			}
			interval = v
		}
		must(cmdPs(want, interval))
	case "io":
		out, err := ioOutput(argOr(args, 1, ""))
		must(err)
		fmt.Print(out)
	case "eta":
		must(cmdEta(argOr(args, 1, "")))
	case "dirs":
		cmdDirs()
	case "k", "kill", "cancel":
		must(cmdCancel(argOr(args, 1, "")))
	case "help", "-h", "--help":
		cmdHelp()
	default:
		die("unknown command: %s (try: slurm help)", args[0])
	}
}
