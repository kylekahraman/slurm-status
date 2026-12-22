package main

import (
	"errors"
	"fmt"
	"os/user"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
)

type node struct {
	name, state  string
	arch         string
	cpus, free   int64 // free CPUs can be given to a job
	mem, memFree int64 // KiB
	mine         int
}

type partition struct {
	name, nodeSpec string
	byDefault, up  bool
	maxSec         int64 // 0: no limit
	memPerCPU      int64 // KiB, 0: no limit
	prio, qos      string
	nodes          []*node
	waiting        int
	limits         map[string]string // per person, nil: unknown
}

// cluster is what the nodes and partitions offer right now.
type cluster struct {
	parts    []*partition
	nodes    []*node
	reasons  map[string]string // why a node is out of service
	maxIndex int64             // array indices must be below this
	noLimits bool              // the limits per person could not be read
}

func loadCluster() (*cluster, error) {
	var nodesOut, partsOut, qosOut, queueOut, confOut, downOut, infoOut string
	var nodesErr, partsErr, qosErr, queueErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		nodesOut, nodesErr = query(15*time.Second, "sinfo", "-h", "-N", "-O", "NodeList:100,Partition:100,StateLong:40,CPUsState:40,Memory:30,AllocMem:30")
	})
	wg.Go(func() { partsOut, partsErr = query(15*time.Second, "scontrol", "show", "partition", "-o") })
	wg.Go(func() {
		qosOut, qosErr = query(15*time.Second, "sacctmgr", "-nP", "show", "qos", "format=name,maxtrespu,maxjobspu,maxsubmitpu,maxwall")
	})
	wg.Go(func() {
		queueOut, queueErr = query(15*time.Second, "squeue", "-h", "-r", "-t", "PD,R", "-o", "%T|%P|%u|%N")
	})
	wg.Go(func() { confOut = runCmd(15*time.Second, "scontrol", "show", "config") })
	wg.Go(func() { downOut = runCmd(15*time.Second, "sinfo", "-h", "-N", "-R", "-O", "NodeList:100,Reason:200") })
	wg.Go(func() { infoOut = runCmd(15*time.Second, "scontrol", "show", "node", "-o") })
	wg.Wait()
	if err := errors.Join(nodesErr, partsErr, queueErr); err != nil {
		return nil, err
	}
	me := ""
	if u, err := user.Current(); err == nil {
		me = u.Username
	}
	c := parseCluster(nodesOut, partsOut, qosOut, queueOut, me)
	c.noLimits = qosErr != nil
	archs := nodeArchs(infoOut)
	for _, n := range c.nodes {
		n.arch = archs[n.name]
	}
	for _, line := range strings.Split(confOut, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "MaxArraySize" {
			c.maxIndex, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	for _, line := range strings.Split(downOut, "\n") {
		if name, why, ok := strings.Cut(line, " "); ok {
			c.reasons[name] = strings.TrimSpace(why)
		}
	}
	return c, nil
}

func parseCluster(nodesOut, partsOut, qosOut, queueOut, me string) *cluster {
	c := &cluster{reasons: map[string]string{}}
	byName := map[string]*partition{}
	for _, line := range strings.Split(partsOut, "\n") {
		v := map[string]string{}
		for _, word := range strings.Fields(line) {
			if key, val, ok := strings.Cut(word, "="); ok {
				v[key] = val
			}
		}
		name := v["PartitionName"]
		if name == "" {
			continue
		}
		p := &partition{name: name, nodeSpec: v["Nodes"], byDefault: v["Default"] == "YES", up: v["State"] == "UP",
			prio: v["PriorityJobFactor"], qos: v["QoS"]}
		p.maxSec, _ = limitSec(v["MaxTime"])
		if mb, err := strconv.ParseInt(v["MaxMemPerCPU"], 10, 64); err == nil {
			p.memPerCPU = mb * 1024
		}
		c.parts = append(c.parts, p)
		byName[name] = p
	}
	nodes := map[string]*node{}
	for _, line := range strings.Split(nodesOut, "\n") {
		f := strings.Fields(line)
		if len(f) < 6 {
			continue
		}
		n := nodes[f[0]]
		if n == nil {
			n = &node{name: f[0], state: f[2]}
			cpus := strings.Split(f[3], "/") // used, idle, other, total
			if len(cpus) == 4 {
				n.free, _ = strconv.ParseInt(cpus[1], 10, 64)
				n.cpus, _ = strconv.ParseInt(cpus[3], 10, 64)
			}
			mem, _ := strconv.ParseInt(f[4], 10, 64)
			used, _ := strconv.ParseInt(f[5], 10, 64)
			n.mem, n.memFree = mem*1024, max(0, mem-used)*1024
			if n.state != "idle" && n.state != "mixed" {
				n.free, n.memFree = 0, 0 // full, reserved or out of service
			}
			nodes[n.name] = n
			c.nodes = append(c.nodes, n)
		}
		if p := byName[strings.TrimSuffix(f[1], "*")]; p != nil {
			p.nodes = append(p.nodes, n)
		}
	}
	for _, line := range strings.Split(qosOut, "\n") {
		f := strings.Split(line, "|")
		if len(f) < 5 {
			continue
		}
		limits := map[string]string{"jobs": f[2], "submit": f[3], "wall": f[4]}
		for _, tres := range strings.Split(f[1], ",") {
			if k, v, ok := strings.Cut(tres, "="); ok {
				limits[k] = v
			}
		}
		for _, p := range c.parts {
			if p.qos == f[0] {
				p.limits = limits
			}
		}
	}
	for _, line := range strings.Split(queueOut, "\n") {
		f := strings.Split(line, "|")
		if len(f) < 4 {
			continue
		}
		if f[0] == "PENDING" {
			for _, name := range strings.Split(f[1], ",") {
				if p := byName[name]; p != nil {
					p.waiting++
				}
			}
		} else if n := nodes[f[3]]; n != nil && f[2] == me {
			n.mine++
		}
	}
	return c
}

// limitSec reads a time limit in any form that Slurm takes. A plain number is
// minutes. It returns 0 for no limit and false for text it cannot read.
func limitSec(s string) (int64, bool) {
	if s == "UNLIMITED" || s == "NONE" || s == "INFINITE" || s == "" {
		return 0, s != ""
	}
	day, clock, hasDay := strings.Cut(s, "-")
	if !hasDay {
		day, clock = "0", s
	}
	parts := strings.Split(clock, ":")
	units := []int64{60, 1} // minutes:seconds
	if hasDay || len(parts) == 3 {
		units = []int64{3600, 60, 1}
	}
	if len(parts) > len(units) {
		return 0, false
	}
	days, err := strconv.ParseInt(day, 10, 32)
	if err != nil {
		return 0, false
	}
	sec := days * 86400
	for i, p := range parts {
		n, err := strconv.ParseInt(p, 10, 32)
		if err != nil {
			return 0, false
		}
		sec += n * units[i]
	}
	return sec, true
}

func longTime(sec int64) string {
	switch {
	case sec == 0:
		return "no limit"
	case sec%86400 == 0:
		return fmt.Sprintf("%d d", sec/86400)
	case sec%3600 == 0:
		return fmt.Sprintf("%d h", sec/3600)
	case sec%60 == 0 && sec < 3600:
		return fmt.Sprintf("%d min", sec/60)
	}
	return fmtSec(sec)
}

// perPerson says in words how much one person may use at once.
func (p *partition) perPerson() string {
	var parts []string
	add := func(key, format string) {
		if v := p.limits[key]; v != "" {
			parts = append(parts, fmt.Sprintf(format, v))
		}
	}
	add("cpu", "%s CPUs")
	if v := p.limits["mem"]; v != "" {
		parts = append(parts, hbytes(memKib(v))+" memory")
	}
	add("gres/gpu", "%s GPUs")
	add("jobs", "%s jobs running")
	add("submit", "%s jobs waiting or running")
	add("wall", "%s per job")
	return strings.Join(parts, ", ")
}

func (p *partition) freeCPUs() (free int64) {
	for _, n := range p.nodes {
		free += n.free
	}
	return free
}

// rows lists the nodes and then the partitions. Both can be selected.
func (c *cluster) rows() []row {
	var free, total int64
	idle := 0
	for _, n := range c.nodes {
		free += n.free
		total += n.cpus
		if n.state == "idle" {
			idle++
		}
	}
	rows := []row{{text: fmt.Sprintf("%s  %d of %d CPUs  ·  %d of %d nodes empty", yellow("FREE NOW"), free, total, idle, len(c.nodes))}, {}, {text: dim(nodeHead)}}
	for _, n := range c.nodes {
		rows = append(rows, row{key: "node " + n.name, id: "node " + n.name, text: c.nodeLine(n)})
	}
	var pools []string
	seen := map[string]bool{}
	for _, p := range c.parts {
		if !seen[p.nodeSpec] {
			seen[p.nodeSpec] = true
			pools = append(pools, p.nodeSpec)
		}
	}
	size := map[string]int{}
	for _, p := range c.parts {
		size[p.nodeSpec]++
	}
	sort.SliceStable(pools, func(i, j int) bool { return size[pools[i]] > size[pools[j]] })
	for _, pool := range pools {
		first := true
		for _, p := range c.parts {
			if p.nodeSpec != pool {
				continue
			}
			if first {
				first = false
				var best node
				var cpus int64
				for _, n := range p.nodes {
					cpus += n.cpus
					if n.free > best.free {
						best = *n
					}
				}
				text := fmt.Sprintf("%d of %d CPUs free", p.freeCPUs(), cpus)
				if best.free > 0 {
					text += fmt.Sprintf("; emptiest node: %d CPUs, %s", best.free, hbytes(best.memFree))
				}
				rows = append(rows, row{}, row{text: cyan("PARTITIONS OF "+shortNode(pool)) + "  " + dim(text)},
					row{text: dim(fmt.Sprintf("%-13s %-9s %-11s %7s %8s  %s", "PARTITION", "MAX TIME", "MEM PER CPU", "WAITING", "PRIORITY", "LIMIT PER PERSON"))})
			}
			name, mem := p.name, "any"
			if p.byDefault {
				name += " *"
			}
			if p.memPerCPU > 0 {
				mem = hbytes(p.memPerCPU)
			}
			note := p.perPerson()
			if c.noLimits {
				note = "unknown"
			}
			if !p.up {
				note = red("closed")
			}
			rows = append(rows, row{key: "part " + p.name, id: "part " + p.name,
				text: strings.TrimRight(fmt.Sprintf("%-13s %-9s %-11s %7d %8s  %s", name, longTime(p.maxSec), mem, p.waiting, p.prio, note), " ")})
		}
	}
	rows = append(rows, row{}, row{text: dim("* used when a job names no partition. A higher priority starts sooner.")})
	if c.maxIndex > 0 {
		rows = append(rows, row{text: dim(fmt.Sprintf("Array indices go up to %d.", c.maxIndex-1))})
	}
	return rows
}

// nodeStart is what the names of all nodes start with, such as "bic-svhpc" for
// bic-svhpcppc01 and bic-svhpcx8601. It never changes while this runs.
var nodeStart atomic.Pointer[string]

// findNodeStart takes the answer of sinfo, such as "bic-ppc[01-25],bic-x86[01-06]".
func findNodeStart(list string) string {
	var heads []string
	inside := false
	for _, part := range strings.FieldsFunc(strings.TrimSpace(list), func(r rune) bool {
		if r == '[' || r == ']' {
			inside = r == '['
		}
		return r == ',' && !inside
	}) {
		head, _, _ := strings.Cut(part, "[")
		heads = append(heads, strings.TrimRight(head, "0123456789"))
	}
	if len(heads) == 0 {
		return ""
	}
	start := heads[0]
	for _, h := range heads {
		for !strings.HasPrefix(h, start) {
			start = start[:len(start)-1]
		}
	}
	// A start that leaves only a number, or is short, stays. So does a digit
	// at its end, which belongs to a number.
	for _, h := range heads {
		if h == start || len(start) < 6 || start[len(start)-1] >= '0' && start[len(start)-1] <= '9' {
			return start[:strings.LastIndexByte(start, '-')+1]
		}
	}
	return start
}

// shortNode leaves out the domain and what all names share. Slurm always gets
// the full names.
func shortNode(name string) string {
	start := nodeStart.Load()
	if start != nil && *start != "" {
		if rest, ok := strings.CutPrefix(name, *start); ok && strings.Trim(rest, "0123456789[]-,") != "" {
			name = strings.ReplaceAll(rest, ","+*start, ",")
		}
	}
	if !strings.ContainsAny(name, "[,") {
		name, _, _ = strings.Cut(name, ".")
	}
	return name
}

const nodeHead = "NODE             STATE      CPUS IN USE      CPUS FREE  MEM FREE  YOUR JOBS"

func (c *cluster) nodeLine(n *node) string {
	state, note := fmt.Sprintf("%-10s", trunc(n.state, 10)), ""
	if n.mine > 0 {
		note = strconv.Itoa(n.mine)
	}
	used := fmt.Sprintf("%-15s", "")
	switch n.state {
	case "idle":
		state = green(state)
	case "mixed", "allocated":
	default:
		state = red(state)
		note = strings.TrimSpace(note + " " + red(c.reasons[n.name]))
	}
	if n.cpus > 0 {
		used = share(n.cpus-n.free, n.cpus, 10, cyan)
	}
	mem := hbytes(n.memFree)
	if mem == "" {
		mem = "0"
	}
	return strings.TrimRight(fmt.Sprintf("%-16s %s %s %10d %9s  %s", trunc(shortNode(n.name), 16), state, used, n.free, mem, note), " ")
}

func (c *cluster) lines() []string {
	var lines []string
	for _, r := range c.rows() {
		lines = append(lines, r.text)
	}
	return lines
}

func freeOutput(string) (string, error) {
	c, err := loadCluster()
	if err != nil {
		return "", err
	}
	return strings.Join(c.lines(), "\n") + "\n", nil
}

type clusterMsg struct {
	c   *cluster
	err error
}

func readCluster() tea.Msg {
	c, err := loadCluster()
	return clusterMsg{c, err}
}

// setting is what a field of the form amounts to: its own text, or the
// value from the script.
func (f *form) setting(long string) string {
	for _, x := range f.fields {
		if x.long == long {
			if v := strings.TrimSpace(x.value); v != "" {
				return v
			}
			return x.fromScript
		}
	}
	return ""
}

func (f *form) partition(c *cluster) *partition {
	name := f.setting("partition")
	for _, p := range c.parts {
		if p.name == name || name == "" && p.byDefault {
			return p
		}
	}
	return nil
}

// checks is what the form shows about the rules of the partition.
func (f *form) checks(c *cluster) []string {
	info, bad, notes := f.rules(c)
	var lines []string
	if info != "" {
		lines = append(lines, dim(info))
	}
	for _, s := range bad {
		lines = append(lines, red(s))
	}
	for _, s := range notes {
		lines = append(lines, yellow(s))
	}
	return lines
}

// rules compares the job with the rules of its partition. Slurm may accept a
// job that breaks them and let it wait forever.
func (f *form) rules(c *cluster) (info string, problems, notes []string) {
	name := f.setting("partition")
	if strings.Contains(name, ",") {
		return
	}
	p := f.partition(c)
	if p == nil {
		if name == "" {
			return
		}
		return "", []string{"there is no partition " + name}, nil
	}
	cpus, tasks := int64(1), 1
	if n, err := strconv.ParseInt(f.setting("cpus-per-task"), 10, 64); err == nil && n > 0 {
		cpus = n
	}
	array := f.setting("array")
	if array != "" {
		tasks = max(1, parseRangeSize(array))
	}
	perCPU := "any"
	if p.memPerCPU > 0 {
		perCPU = hbytes(p.memPerCPU)
	}
	info = fmt.Sprintf("%s: up to %s, %s memory per CPU, %d CPUs free now", p.name, longTime(p.maxSec), perCPU, p.freeCPUs())
	if own := p.perPerson(); own != "" {
		info += "; per person " + own
	}
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	if !p.up {
		bad("%s is closed", p.name)
	}
	if text := f.setting("time"); text != "" {
		if sec, ok := limitSec(text); !ok {
			bad("cannot read the time %s", text)
		} else if p.maxSec > 0 && (sec > p.maxSec || sec == 0) {
			bad("%s is longer than %s allows, so the job would not start", text, p.name)
		}
	}
	mem := f.setting("mem")
	if allDigits(mem) {
		mem += "M"
	}
	need := memKib(mem)
	if p.memPerCPU > 0 && need > p.memPerCPU*cpus {
		cpus = (need + p.memPerCPU - 1) / p.memPerCPU
		notes = append(notes, fmt.Sprintf("%s is over %s per CPU: ask for %d CPUs, or take a partition with more memory", mem, perCPU, cpus))
	}
	fits := len(p.nodes) == 0
	for _, n := range p.nodes {
		fits = fits || n.cpus >= cpus && n.mem >= need
	}
	if !fits {
		bad("no node of %s has %d CPUs and %s", p.name, cpus, hbytes(need))
	}
	if n, err := strconv.ParseInt(p.limits["cpu"], 10, 64); err == nil && cpus > n {
		bad("%d CPUs are more than the %d that one person may use", cpus, n)
	}
	if v := memKib(p.limits["mem"]); v > 0 && need > v {
		bad("%s is more than the %s that one person may use", mem, hbytes(v))
	}
	if n, err := strconv.Atoi(p.limits["submit"]); err == nil && tasks > n {
		bad("%d tasks are more than the %d jobs that one person may submit", tasks, n)
	}
	spec, _, _ := strings.Cut(array, "%")
	for _, part := range strings.Split(spec, ",") {
		if _, end, isRange := strings.Cut(part, "-"); isRange {
			part, _, _ = strings.Cut(end, ":")
		}
		if n, err := strconv.ParseInt(part, 10, 64); err == nil && c.maxIndex > 0 && n >= c.maxIndex {
			bad("array index %d is over the highest one, %d", n, c.maxIndex-1)
		}
	}
	return info, problems, notes
}

// nextPartition steps through the partitions, starting from the current one.
func (f *form) nextPartition(c *cluster, step int) string {
	at := -1
	cur := f.partition(c)
	for i, p := range c.parts {
		if p == cur {
			at = i
		}
	}
	if at < 0 && step < 0 {
		at = 0
	}
	n := len(c.parts)
	if n == 0 {
		return ""
	}
	return c.parts[(at+step+n)%n].name
}
