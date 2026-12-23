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
	jobLimits      map[string]string // per job
	defMemPerCPU   int64             // KiB, for jobs that name no memory
	defMemPerNode  int64
	memPerNode     int64 // KiB, 0: no limit
	cpusPerNode    int64
	maxNodes       int64
	defaultSec     int64 // for jobs that name no time
	mine           int   // own jobs, waiting or running
}

// cluster is what the nodes and partitions offer right now.
type cluster struct {
	parts    []*partition
	nodes    []*node
	reasons  map[string]string // why a node is out of service
	maxIndex int64             // array indices must be below this
	noLimits bool              // the limits per person could not be read

	me, account string // the user and their default account
	qos         map[string]*limitSet
	assocs      []*assoc
	limitsErr   error // why the limits of QOS or accounts are unknown
	notEnforced bool  // Slurm is set up to ignore them
}

func loadCluster() (*cluster, error) {
	var nodesOut, partsOut, qosOut, queueOut, confOut, downOut, infoOut, assocOut, userOut string
	var nodesErr, partsErr, qosErr, queueErr, assocErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		nodesOut, nodesErr = query(15*time.Second, "sinfo", "-h", "-N", "-O", "NodeList:100,Partition:100,StateLong:40,CPUsState:40,Memory:30,AllocMem:30")
	})
	wg.Go(func() { partsOut, partsErr = query(15*time.Second, "scontrol", "show", "partition", "-o") })
	wg.Go(func() {
		qosOut, qosErr = query(15*time.Second, "sacctmgr", "-P", "show", "qos", "format=name,flags,maxtresperjob,maxtrespernode,maxtresperuser,maxtresperaccount,mintresperjob,maxtresmins,grptres,grptresmins,maxwall,maxjobsperuser,maxjobsperaccount,maxsubmitjobsperuser,maxsubmitjobsperaccount,grpjobs,grpsubmitjobs")
	})
	wg.Go(func() {
		assocOut, assocErr = query(15*time.Second, "sacctmgr", "-P", "show", "assoc", "format=cluster,account,user,partition,parentname,defaultqos,maxtresperjob,maxtrespernode,maxtresmins,maxwall,maxjobs,maxsubmitjobs,grptres,grptresmins,grpjobs,grpsubmitjobs")
	})
	wg.Go(func() {
		if u, err := user.Current(); err == nil {
			userOut = runCmd(15*time.Second, "sacctmgr", "-nP", "show", "user", u.Username, "format=defaultaccount")
		}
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
	c := parseCluster(nodesOut, partsOut, queueOut, me)
	c.account = strings.TrimSpace(userOut)
	c.noLimits, c.limitsErr = qosErr != nil, errors.Join(qosErr, assocErr)
	clusterName := ""
	archs := nodeArchs(infoOut)
	for _, n := range c.nodes {
		n.arch = archs[n.name]
	}
	for _, line := range strings.Split(confOut, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "MaxArraySize" {
			c.maxIndex, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		} else if ok && strings.TrimSpace(k) == "ClusterName" {
			clusterName = strings.TrimSpace(v)
		} else if ok && strings.TrimSpace(k) == "AccountingStorageEnforce" {
			c.notEnforced = !strings.Contains(v, "limits") && !strings.Contains(v, "safe")
		}
	}
	c.addLimits(qosOut, assocOut, clusterName)
	for _, line := range strings.Split(downOut, "\n") {
		if name, why, ok := strings.Cut(line, " "); ok {
			c.reasons[name] = strings.TrimSpace(why)
		}
	}
	return c, nil
}

func parseCluster(nodesOut, partsOut, queueOut, me string) *cluster {
	c := &cluster{reasons: map[string]string{}, me: me}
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
		p.defaultSec, _ = limitSec(v["DefaultTime"])
		number := func(key string) int64 { // UNLIMITED gives 0
			n, _ := strconv.ParseInt(v[key], 10, 64)
			return n
		}
		p.memPerCPU, p.defMemPerCPU = number("MaxMemPerCPU")*1024, number("DefMemPerCPU")*1024
		p.memPerNode, p.defMemPerNode = number("MaxMemPerNode")*1024, number("DefMemPerNode")*1024
		p.cpusPerNode, p.maxNodes = number("MaxCPUsPerNode"), number("MaxNodes")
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
	for _, line := range strings.Split(queueOut, "\n") {
		f := strings.Split(line, "|")
		if len(f) < 4 {
			continue
		}
		if p := byName[f[1]]; p != nil && f[2] == me {
			p.mine++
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

// perJob says in words how much one job may ask for.
func (p *partition) perJob() string {
	var parts []string
	for _, k := range []string{"cpu", "mem", "node", "gres/gpu"} {
		if n, ok := amountOf(k, p.jobLimits[k]); ok {
			parts = append(parts, amountText(k, n))
		}
	}
	return strings.Join(parts, ", ")
}

// limitText is perJob and perPerson in one line.
func (p *partition) limitText() string {
	var parts []string
	if own := p.perJob(); own != "" {
		parts = append(parts, "per job "+own)
	}
	if own := p.perPerson(); own != "" {
		parts = append(parts, "per person "+own)
	}
	return strings.Join(parts, "; ")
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
					row{text: dim(fmt.Sprintf("%-13s %-9s %-11s %7s %8s  %s", "PARTITION", "MAX TIME", "MEM PER CPU", "WAITING", "PRIORITY", "LIMITS"))})
			}
			name, mem := p.name, "any"
			if p.byDefault {
				name += " *"
			}
			if p.memPerCPU > 0 {
				mem = hbytes(p.memPerCPU)
			}
			note := p.limitText()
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

func (f *form) partition(c *cluster) *partition { return c.partition(f.setting("partition")) }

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
	r := f.request()
	if p := c.partition(r.partition); p != nil {
		perCPU := "any"
		if p.memPerCPU > 0 {
			perCPU = hbytes(p.memPerCPU)
		}
		info = fmt.Sprintf("%s: up to %s, %s memory per CPU, %d CPUs free now", p.name, longTime(p.maxSec), perCPU, p.freeCPUs())
		if own := p.perJob(); own != "" {
			info += "; per job " + own
		}
		if own := p.perPerson(); own != "" {
			info += "; per person " + own
		}
	}
	problems, notes = c.judge(r)
	return info, problems, notes
}

// request is what the form asks for, with the options it does not show.
func (f *form) request() *request {
	line, _ := parseSbatch(f.kept)
	for _, x := range f.fields {
		if v := strings.TrimSpace(x.value); x.long != "" && v != "" {
			line = append(line, sbatchOption{name: x.long, value: v})
		}
	}
	return readRequest(f.script, line, f.environ())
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
