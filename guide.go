package main

import (
	"fmt"
	"sort"
	"strings"
)

// nodeArchs reads the processor type of every node. A program built for one
// type does not run on another.
func nodeArchs(out string) map[string]string {
	archs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		name, arch := "", ""
		for _, word := range strings.Fields(line) {
			if v, ok := strings.CutPrefix(word, "NodeName="); ok {
				name = v
			} else if v, ok := strings.CutPrefix(word, "Arch="); ok {
				arch = v
			}
		}
		if name != "" && arch != "" {
			archs[name] = arch
		}
	}
	return archs
}

// guide explains the cluster to an agent, from what Slurm says right now.
func (c *cluster) guide(archs map[string]string) string {
	var b strings.Builder
	b.WriteString("HOW TO CHOOSE A PARTITION\n")
	b.WriteString("1. Take the processor type that your programs are built for.\n")
	b.WriteString("2. Of the partitions that allow your time and memory per CPU, take the one with the highest priority number: it starts soonest.\n")
	b.WriteString("3. Memory per CPU is a hard limit. For more, take a partition with more memory or ask for more CPUs.\n")
	b.WriteString("4. A job over any limit, such as the CPUs per job, is refused here. Slurm itself would accept it and never start it. G means 1024 MiB.\n")
	if c.maxIndex > 0 {
		fmt.Fprintf(&b, "5. Array indices go up to %d. Use one array for many subjects, not many jobs.\n", c.maxIndex-1)
	}
	b.WriteString("\nPARTITIONS: name, longest time, memory per CPU, priority\n")

	pools := map[string][]*partition{}
	var order []string
	for _, p := range c.parts {
		if !p.up {
			continue
		}
		if pools[p.nodeSpec] == nil {
			order = append(order, p.nodeSpec)
		}
		pools[p.nodeSpec] = append(pools[p.nodeSpec], p)
	}
	sort.SliceStable(order, func(i, j int) bool { return len(pools[order[i]]) > len(pools[order[j]]) })
	for _, spec := range order {
		parts := pools[spec]
		types := map[string]bool{}
		var cpus, mem int64
		for _, n := range parts[0].nodes {
			if a := archs[n.name]; a != "" {
				types[a] = true
			}
			cpus, mem = max(cpus, n.cpus), max(mem, n.mem)
		}
		var names []string
		for a := range types {
			names = append(names, a)
		}
		sort.Strings(names)
		arch := strings.Join(names, " and ")
		if arch == "" {
			arch = "unknown processor"
		}
		fmt.Fprintf(&b, "%s: %s, %d nodes, %d CPUs free, largest node %d CPUs and %s\n",
			spec, arch, len(parts[0].nodes), parts[0].freeCPUs(), cpus, hbytes(mem))
		for _, p := range parts {
			perCPU := "any memory"
			if p.memPerCPU > 0 {
				perCPU = hbytes(p.memPerCPU)
			}
			fmt.Fprintf(&b, "  %s %s %s %s", p.name, strings.ReplaceAll(longTime(p.maxSec), " ", ""), perCPU, p.prio)
			if p.byDefault {
				b.WriteString(" default")
			}
			if own := p.limitText(); own != "" {
				b.WriteString("; " + own)
			}
			if p.waiting > 0 {
				fmt.Fprintf(&b, "; %d waiting", p.waiting)
			}
			b.WriteByte('\n')
		}
	}
	if c.noLimits {
		b.WriteString("The limits per person could not be read.\n")
	}
	b.WriteString(`
WORKFLOW: cluster tool, or the command in a shell on the cluster
1. cluster_submit, or slurm submit [sbatch options] script [args]. It refuses a job that must fail or can never start.
2. Do not poll. Run the notify command from the answer in the background, or use cluster_wait, or slurm wait <id>.
3. After a failure: cluster_failures, or slurm f --brief <id>. Fix the cause.
4. cluster_rerun, or slurm rerun <id> -y. It runs only the failed tasks again.
Try one task of a new array before all of them.
`)
	return b.String()
}

func cmdGuide() error {
	c, err := loadCluster()
	if err != nil {
		return err
	}
	archs := map[string]string{}
	for _, n := range c.nodes {
		archs[n.name] = n.arch
	}
	fmt.Print(c.guide(archs))
	return nil
}
