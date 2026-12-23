package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// limitSet holds the limits of one QOS or one association. The keys of tres are
// "job", "node", "user", "account", "group", "min", "minutes" and
// "groupminutes"; each holds amounts such as cpu=2.
type limitSet struct {
	who     string
	tres    map[string]map[string]string
	wall    string
	jobs    map[string]string // jobs that run at once, by "user", "account" or "group"
	submits map[string]string // jobs that wait or run
	over    bool              // a QOS that goes before that of the partition
	queued  int               // own jobs that count against it now
}

// table reads the output of sacctmgr -P, whose first line names the columns.
func table(out string) (rows []map[string]string) {
	var head []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "|")
		if head == nil {
			head = f
			continue
		}
		row := map[string]string{}
		for i := range min(len(f), len(head)) {
			row[head[i]] = f[i]
		}
		rows = append(rows, row)
	}
	return rows
}

func amounts(s string) map[string]string {
	m := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(part, "="); ok {
			m[k] = v
		}
	}
	return m
}

func newLimitSet(who string, v map[string]string) *limitSet {
	first := func(names ...string) string { // a QOS and an association name them differently
		for _, n := range names {
			if v[n] != "" {
				return v[n]
			}
		}
		return ""
	}
	return &limitSet{
		who: who,
		tres: map[string]map[string]string{
			"job": amounts(v["MaxTRES"]), "node": amounts(v["MaxTRESPerNode"]), "user": amounts(v["MaxTRESPU"]),
			"account": amounts(v["MaxTRESPA"]), "group": amounts(v["GrpTRES"]), "min": amounts(v["MinTRES"]),
			"minutes": amounts(v["MaxTRESMins"]), "groupminutes": amounts(v["GrpTRESMins"]),
		},
		wall:    v["MaxWall"],
		jobs:    map[string]string{"user": first("MaxJobsPU", "MaxJobs"), "account": v["MaxJobsPA"], "group": v["GrpJobs"]},
		submits: map[string]string{"user": first("MaxSubmitPU", "MaxSubmit"), "account": v["MaxSubmitPA"], "group": v["GrpSubmit"]},
		over:    strings.Contains(v["Flags"], "OverPartQOS"),
	}
}

// request is what a job asks for, with every option that counts against a limit.
type request struct {
	partition, qos, account, array string
	time                           string
	nodes, tasks, perNode, perTask int64 // 0: not given
	minCPUs                        int64
	mem, memPerCPU                 string
	gres                           map[string]int64 // per node
	gpus, gpusPerTask              int64
	exclusive                      bool
}

// Variables that sbatch reads. They go before the script and after the command line.
var sbatchEnv = map[string]string{
	"SBATCH_PARTITION": "partition", "SBATCH_QOS": "qos", "SBATCH_ACCOUNT": "account", "SBATCH_ARRAY_INX": "array",
	"SBATCH_TIMELIMIT": "time", "SBATCH_MEM_PER_NODE": "mem", "SBATCH_MEM_PER_CPU": "mem-per-cpu",
	"SBATCH_GRES": "gres", "SBATCH_GPUS": "gpus", "SBATCH_GPUS_PER_NODE": "gpus-per-node",
	"SBATCH_GPUS_PER_TASK": "gpus-per-task", "SBATCH_EXCLUSIVE": "exclusive",
}

func readRequest(script, line []sbatchOption, env []string) *request {
	r := &request{gres: map[string]int64{}}
	var fromEnv []sbatchOption
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if name := sbatchEnv[k]; name != "" {
			fromEnv = append(fromEnv, sbatchOption{name: name, value: v})
		}
	}
	for _, o := range slices.Concat(script, fromEnv, line) {
		r.set(o)
	}
	return r
}

func (r *request) set(o sbatchOption) {
	v := strings.TrimSpace(o.value)
	// The last part of node:type:4, and the smaller end of 2-4 nodes.
	count := func() int64 {
		text, _, _ := strings.Cut(v[strings.LastIndexByte(v, ':')+1:], "-")
		n, _ := strconv.ParseInt(text, 10, 64)
		return n
	}
	switch o.name {
	case "partition", "p":
		r.partition = v
	case "qos", "q":
		r.qos = v
	case "account", "A":
		r.account = v
	case "array", "a":
		r.array = v
	case "time", "t":
		r.time = v
	case "nodes", "N":
		r.nodes = count()
	case "ntasks", "n":
		r.tasks = count()
	case "ntasks-per-node":
		r.perNode = count()
	case "cpus-per-task", "c":
		r.perTask = count()
	case "mincpus":
		r.minCPUs = count()
	case "mem":
		r.mem, r.memPerCPU = v, ""
	case "mem-per-cpu":
		r.mem, r.memPerCPU = "", v
	case "gres":
		r.gres = map[string]int64{}
		for _, g := range strings.Split(v, ",") {
			g, _, _ = strings.Cut(strings.TrimPrefix(g, "gres:"), "(")
			parts := strings.Split(g, ":")
			n := int64(1)
			if last, err := strconv.ParseInt(parts[len(parts)-1], 10, 64); err == nil && len(parts) > 1 {
				n, parts = last, parts[:len(parts)-1]
			}
			if parts[0] == "" || parts[0] == "none" {
				continue
			}
			r.gres["gres/"+parts[0]] += n
			if len(parts) > 1 {
				r.gres["gres/"+strings.Join(parts, ":")] += n
			}
		}
	case "gpus", "G":
		r.gpus = count()
	case "gpus-per-node":
		r.gres["gres/gpu"] = count()
	case "gpus-per-task":
		r.gpusPerTask = count()
	case "exclusive":
		r.exclusive = v != "user" && v != "mcs"
	}
}

func mebi(s string) int64 { // memory without a unit is in MiB
	if allDigits(s) {
		s += "M"
	}
	return memKib(s)
}

// size works out what Slurm would count for the job in a partition: in total
// and on one node. A job over the memory per CPU gets more CPUs.
func (r *request) size(p *partition) (total, node map[string]int64, raised int64) {
	nodes := max(1, r.nodes)
	tasks := r.tasks
	if tasks == 0 {
		tasks = nodes * max(1, r.perNode)
	}
	perTask := max(1, r.perTask)
	var smallest, smallestMem int64
	for _, n := range p.nodes {
		if n.cpus > 0 && (smallest == 0 || n.cpus < smallest) {
			smallest = n.cpus
		}
		if n.mem > 0 && (smallestMem == 0 || n.mem < smallestMem) {
			smallestMem = n.mem
		}
	}
	asked := tasks * perTask
	cpus, onNode := asked, max((tasks+nodes-1)/nodes*perTask, r.minCPUs)
	mem, perCPU := mebi(r.mem), mebi(r.memPerCPU)
	if r.mem == "" && r.memPerCPU == "" {
		if p.defMemPerCPU > 0 {
			perCPU = p.defMemPerCPU
		} else {
			mem = p.defMemPerNode
		}
	}
	switch {
	case perCPU > 0:
		mem = perCPU * onNode
		if p.memPerCPU > 0 && perCPU > p.memPerCPU {
			onNode *= (perCPU + p.memPerCPU - 1) / p.memPerCPU
			raised = onNode
		}
	case r.mem != "" && mem == 0: // --mem=0 is all memory of the node
		mem = smallestMem
	}
	if r.mem != "" && p.memPerCPU > 0 && mem > p.memPerCPU*onNode {
		onNode = (mem + p.memPerCPU - 1) / p.memPerCPU
		raised = onNode
	}
	allMem := mem * nodes
	if perCPU > 0 && r.minCPUs == 0 {
		allMem = perCPU * asked // the tasks may not fill the last node
	}
	if r.exclusive {
		onNode = max(onNode, smallest)
	}
	if raised > 0 || r.exclusive || r.minCPUs > 0 {
		cpus = max(cpus, onNode*nodes)
	}
	node = map[string]int64{"cpu": onNode, "mem": mem, "node": 1}
	total = map[string]int64{"cpu": cpus, "mem": allMem, "node": nodes}
	for k, n := range r.gres {
		node[k], total[k] = n, n*nodes
	}
	if gpus := max(r.gpus, r.gpusPerTask*tasks); gpus > total["gres/gpu"] {
		total["gres/gpu"], node["gres/gpu"] = gpus, (gpus+nodes-1)/nodes
	}
	return total, node, raised
}

// mibText is exact, because a limit such as 16000M is not a round number of G.
func mibText(kib int64) string {
	if kib%(1<<20) == 0 {
		return fmt.Sprintf("%dG", kib>>20)
	}
	return fmt.Sprintf("%dM", (kib+1023)/1024)
}

func amountText(k string, n int64) string {
	switch k {
	case "cpu":
		return plural(int(n), "CPU")
	case "mem":
		return mibText(n) + " memory"
	case "node":
		return plural(int(n), "node")
	case "gres/gpu":
		return plural(int(n), "GPU")
	}
	return fmt.Sprintf("%d %s", n, k)
}

func amountOf(k, v string) (int64, bool) {
	if k == "mem" {
		return memKib(v), v != ""
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil
}

// limitSets are the rules that count for a job in a partition, the strongest
// first: Slurm takes each limit from the first of them that sets it.
func (c *cluster) limitSets(p *partition, r *request) []*limitSet {
	assocs := c.assocsFor(p, r)
	name := r.qos
	if name == "" && len(assocs) > 0 {
		name = assocs[0].defaultQOS
	}
	if name == "" {
		name = "normal"
	}
	var sets []*limitSet
	part, job := c.qos[p.qos], c.qos[name]
	if job != nil && job != part && job.over {
		part, job = job, part
	}
	for _, s := range []*limitSet{part, job} {
		if s != nil && !slices.Contains(sets, s) {
			sets = append(sets, s)
		}
	}
	for _, a := range assocs {
		sets = append(sets, a.limits)
	}
	return sets
}

type assoc struct {
	account, user, partition, parent, defaultQOS string
	limits                                       *limitSet
}

// assocsFor finds the association of the user and those of its accounts above.
func (c *cluster) assocsFor(p *partition, r *request) (list []*assoc) {
	account := r.account
	if account == "" {
		account = c.account
	}
	var own *assoc
	for _, a := range c.assocs {
		if a.user == c.me && a.user != "" && (account == "" || a.account == account) && (a.partition == p.name || a.partition == "" && own == nil) {
			own = a
		}
	}
	if own == nil {
		return nil
	}
	list = append(list, own)
	for name := own.account; name != "" && len(list) < 20; {
		i := slices.IndexFunc(c.assocs, func(a *assoc) bool { return a.user == "" && a.account == name })
		if i < 0 {
			break
		}
		list = append(list, c.assocs[i])
		if name == c.assocs[i].parent {
			break
		}
		name = c.assocs[i].parent
	}
	return list
}

// addLimits takes the QOS and associations from sacctmgr.
func (c *cluster) addLimits(qosOut, assocOut, clusterName string) {
	c.qos = map[string]*limitSet{}
	for _, v := range table(qosOut) {
		c.qos[v["Name"]] = newLimitSet("QOS "+v["Name"], v)
	}
	for _, p := range c.parts {
		if s := c.qos[p.qos]; s != nil {
			s.queued += p.mine
			p.limits = map[string]string{"jobs": s.jobs["user"], "submit": s.submits["user"], "wall": s.wall}
			for k, v := range s.tres["user"] {
				p.limits[k] = v
			}
			p.jobLimits = s.tres["job"]
		}
	}
	all := 0
	for _, p := range c.parts {
		all += p.mine
	}
	for _, v := range table(assocOut) {
		if v["Cluster"] != "" && clusterName != "" && !strings.EqualFold(v["Cluster"], clusterName) {
			continue
		}
		a := &assoc{account: v["Account"], user: v["User"], partition: v["Partition"], parent: v["Par Name"], defaultQOS: v["Def QOS"]}
		who := "account " + a.account
		if a.user != "" {
			who = "your account " + a.account
		} else {
			// Shown as the default for its users, who have a copy; only the
			// group limits are its own.
			v = map[string]string{"GrpTRES": v["GrpTRES"], "GrpTRESMins": v["GrpTRESMins"], "GrpJobs": v["GrpJobs"], "GrpSubmit": v["GrpSubmit"]}
		}
		a.limits = newLimitSet(who, v)
		a.limits.queued = all
		c.assocs = append(c.assocs, a)
	}
}

var scopeText = map[string]string{
	"job": "per job", "node": "per node", "user": "for one person at once", "account": "for one account at once",
	"group": "for all jobs together",
}

// fits compares a job with every rule of a partition. A problem means that the
// job would be rejected or wait forever; a note does not stop it.
func (c *cluster) fits(p *partition, r *request) (problems, notes []string) {
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	note := func(format string, a ...any) { notes = append(notes, fmt.Sprintf(format, a...)) }
	if !p.up {
		bad("%s is closed", p.name)
	}
	total, node, raised := r.size(p)

	sec, known := limitSec(r.time)
	if r.time == "" {
		sec, known = p.defaultSec, p.defaultSec > 0
		if !known {
			sec, known = p.maxSec, p.maxSec > 0
		}
	} else if !known {
		bad("cannot read the time %s", r.time)
	} else if p.maxSec > 0 && (sec > p.maxSec || sec == 0) {
		bad("%s is longer than the %s that %s allows, so the job would not start", r.time, longTime(p.maxSec), p.name)
	}

	if raised > 0 {
		note("%s is over the %s per CPU of %s, so Slurm raises the CPUs: ask for %s per node, or take a partition with more memory",
			mibText(node["mem"]), mibText(p.memPerCPU), p.name, plural(int(raised), "CPU"))
	}
	if p.memPerNode > 0 && node["mem"] > p.memPerNode {
		bad("asks for %s, but %s allows %s per node", amountText("mem", node["mem"]), p.name, mibText(p.memPerNode))
	}
	if p.cpusPerNode > 0 && node["cpu"] > p.cpusPerNode {
		bad("asks for %s on a node, but %s allows %d per node", amountText("cpu", node["cpu"]), p.name, p.cpusPerNode)
	}
	if p.maxNodes > 0 && total["node"] > p.maxNodes {
		bad("asks for %s, but %s allows %d", amountText("node", total["node"]), p.name, p.maxNodes)
	}
	if len(p.nodes) > 0 {
		var fit int64
		for _, n := range p.nodes {
			if n.cpus >= node["cpu"] && n.mem >= node["mem"] {
				fit++
			}
		}
		if fit == 0 {
			bad("no node of %s has %s and %s", p.name, amountText("cpu", node["cpu"]), amountText("mem", node["mem"]))
		} else if fit < total["node"] {
			bad("only %d nodes of %s have %s and %s, and the job needs %d", fit, p.name, amountText("cpu", node["cpu"]), amountText("mem", node["mem"]), total["node"])
		}
	}

	tasks := 1
	if r.array != "" {
		tasks = max(1, parseRangeSize(r.array))
	}
	spec, throttle, _ := strings.Cut(r.array, "%")
	for _, part := range strings.Split(spec, ",") {
		if _, end, isRange := strings.Cut(part, "-"); isRange {
			part, _, _ = strings.Cut(end, ":")
		}
		if n, err := strconv.ParseInt(part, 10, 64); err == nil && c.maxIndex > 0 && n >= c.maxIndex {
			bad("array index %d is over the highest one, %d", n, c.maxIndex-1)
		}
	}
	atOnce := tasks
	if n, err := strconv.Atoi(throttle); err == nil && n > 0 {
		atOnce = min(tasks, n)
	}

	if c.notEnforced {
		return problems, notes
	}
	seen := map[string]bool{}
	first := func(key string) bool { // a stronger rule may have set this limit
		was := seen[key]
		seen[key] = true
		return !was
	}
	atMost := tasks // how many tasks can run at once
	for _, s := range c.limitSets(p, r) {
		where := s.who
		if s == c.qos[p.qos] {
			where = p.name
		}
		// The group limits of each account count, not only the nearest.
		scoped := func(scope, k string) string {
			if strings.HasPrefix(scope, "group") && strings.HasPrefix(s.who, "account ") {
				return s.who + scope + k
			}
			return scope + k
		}
		for _, scope := range []string{"job", "node", "user", "account", "group", "min", "minutes", "groupminutes"} {
			keys := make([]string, 0, len(s.tres[scope]))
			for k := range s.tres[scope] {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				limit, ok := amountOf(k, s.tres[scope][k])
				if !ok || !first(scoped(scope, k)) {
					continue
				}
				if k == "billing" || k == "energy" || strings.HasPrefix(k, "license") || strings.HasPrefix(k, "bb/") || strings.HasPrefix(k, "fs/") {
					note("%s limits %s to %s (%s), which this check cannot compare", where, k, s.tres[scope][k], scope)
					continue
				}
				have := total[k]
				switch scope {
				case "node":
					have = node[k]
				case "minutes", "groupminutes":
					if !known {
						continue
					}
					if have*sec > limit*60 {
						bad("asks for %s for %s, but %s allows %s times minutes", amountText(k, have), longTime(sec), where, amountText(k, limit))
					}
					continue
				case "min":
					if have < limit {
						bad("asks for %s, but %s needs at least %s", amountText(k, have), where, amountText(k, limit))
					}
					continue
				}
				if have > limit {
					bad("asks for %s, but %s allows %s %s", amountText(k, have), where, amountText(k, limit), scopeText[scope])
				} else if have > 0 && (scope == "user" || scope == "account" || scope == "group") {
					atMost = min(atMost, int(limit/have))
				}
			}
		}
		if limit, ok := limitSec(s.wall); ok && limit > 0 && first("wall") && r.time != "" && sec > limit {
			bad("%s is longer than the %s that %s allows, so the job would not start", r.time, longTime(limit), where)
		}
		for _, scope := range []string{"user", "account", "group"} {
			if n, err := strconv.Atoi(s.jobs[scope]); err == nil && first(scoped(scope, " jobs")) {
				if n == 0 {
					bad("%s lets no job run", where)
				}
				atMost = min(atMost, n)
			}
			if n, err := strconv.Atoi(s.submits[scope]); err == nil && first(scoped(scope, " submit")) && tasks+s.queued > n {
				text := fmt.Sprintf("%s are more than the %d jobs that %s allows to wait or run %s", plural(tasks, "task"), n, where, scopeText[scope])
				if s.queued > 0 {
					text += fmt.Sprintf("; you already have %d", s.queued)
				}
				bad("%s", text)
			}
		}
	}
	if len(problems) == 0 && atMost < atOnce {
		note("only %d of the %d tasks can run at once, because of the limits of %s; the others wait", max(1, atMost), tasks, p.name)
	}
	return problems, notes
}

func (c *cluster) partition(name string) *partition {
	for _, p := range c.parts {
		if p.name == name || name == "" && p.byDefault {
			return p
		}
	}
	return nil
}

// judge is fits for all partitions that a job names. It can run if one takes it.
func (c *cluster) judge(r *request) (problems, notes []string) {
	names := strings.Split(r.partition, ",")
	var refused []string
	for _, name := range names {
		p := c.partition(strings.TrimSpace(name))
		if p == nil {
			if name == "" {
				return []string{"names no partition, and this cluster has no default one"}, nil
			}
			return []string{"there is no partition " + name}, nil
		}
		bad, note := c.fits(p, r)
		problems = append(problems, bad...)
		notes = append(notes, note...)
		if len(bad) > 0 {
			refused = append(refused, bad...)
		}
	}
	if len(names) > 1 {
		for _, name := range names {
			if bad, _ := c.fits(c.partition(strings.TrimSpace(name)), r); len(bad) == 0 {
				return nil, append(notes, refused...)
			}
		}
	}
	return problems, notes
}

// others are the partitions with the same processor that take the job as it
// is, best first. Those with limits per person are for other uses.
func (c *cluster) others(r *request) (names []string) {
	first, _, _ := strings.Cut(r.partition, ",")
	now := c.partition(first)
	var list []*partition
	for _, p := range c.parts {
		if a, b := now.arch(), p.arch(); p == now || a != b && a != "" && b != "" {
			continue
		}
		if bad, notes := c.fits(p, r); len(bad)+len(notes) == 0 {
			list = append(list, p)
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if a, b := list[i].perPerson() == "", list[j].perPerson() == ""; a != b {
			return a
		}
		a, _ := strconv.Atoi(list[i].prio)
		b, _ := strconv.Atoi(list[j].prio)
		return a > b
	})
	for _, p := range list[:min(3, len(list))] {
		names = append(names, p.name)
	}
	return names
}

// checkLimits compares the job of an sbatch call with all limits. If Slurm does
// not tell them, that is a problem too: nobody knows whether the job can run.
func checkLimits(dir string, args, env []string, stdin string) (problems, notes []string) {
	c, err := loadCluster()
	if err == nil && !c.notEnforced {
		err = c.limitsErr
	}
	if err != nil {
		return []string{"the limits could not be read, so it is not known whether the job can run; try again (" + err.Error() + ")"}, nil
	}
	line, rest := parseSbatch(args)
	script := parseDirectives(stdin)
	if len(rest) > 0 {
		script = directives(findScript(dir, rest[0]))
	}
	r := readRequest(script, line, env)
	problems, notes = c.judge(r)
	if len(problems) > 0 {
		if names := c.others(r); len(names) > 0 {
			problems[len(problems)-1] += "; as it is, the job fits " + strings.Join(names, ", ")
		}
	}
	return problems, notes
}

// findScript looks where sbatch does: a plain name may also be on PATH.
func findScript(dir, name string) string {
	path := name
	if !filepath.IsAbs(name) {
		path = filepath.Join(dir, name)
	}
	if _, err := os.Stat(path); err != nil && !strings.Contains(name, "/") {
		if found, err := exec.LookPath(name); err == nil {
			return found
		}
	}
	return path
}

// guardMark is in the script guard/sbatch, which calls this program.
const guardMark = "slurm-status guard"

var guardRe = regexp.MustCompile(regexp.QuoteMeta(guardMark))

// realSbatch is the sbatch of Slurm, not the guard that stands before it on PATH.
func realSbatch() (string, error) {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		path := filepath.Join(dir, "sbatch")
		info, err := os.Stat(path)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			continue
		}
		if info.Size() < 4096 {
			if data, err := os.ReadFile(path); err == nil && guardRe.Match(data) {
				continue
			}
		}
		return path, nil
	}
	return "", errors.New("there is no sbatch on PATH")
}
