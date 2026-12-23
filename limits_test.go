package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// limitCluster has one partition p with the given limits of its QOS, of the
// QOS "normal", and of the accounts.
func limitCluster(part, partQOS, normal, assocs, queue string) *cluster {
	c := parseCluster("n1 p* idle 0/64/0/64 256000 0\nn2 p* idle 0/32/0/32 128000 0\n",
		"PartitionName=p Default=YES QoS=pq MaxTime=06:00:00 Nodes=n[1-2] State=UP DefMemPerCPU=8000 MaxMemPerCPU=16000 "+part+"\n", queue, "me")
	row := func(name, v string) string { // key=value;key=value to a table with one line
		head, line := "Name", name
		for _, kv := range strings.Split(v, ";") {
			if k, x, ok := strings.Cut(kv, ":"); ok {
				head, line = head+"|"+k, line+"|"+x
			}
		}
		return head + "\n" + line + "\n"
	}
	c.addLimits(row("pq", partQOS), assocs, "")
	extra := &cluster{}
	extra.addLimits(row("normal", normal), "", "")
	c.qos["normal"] = extra.qos["normal"]
	return c
}

func judgeLine(c *cluster, line string, env ...string) (string, string) {
	opts, _ := parseSbatch(strings.Fields(line))
	bad, notes := c.judge(readRequest(nil, opts, env))
	return strings.Join(bad, "\n"), strings.Join(notes, "\n")
}

func TestEveryLimit(t *testing.T) {
	assocs := "Account|User|Partition|Par Name|Def QOS|MaxTRES|MaxWall|MaxSubmit|GrpTRES\nroot|||||||||\nlab|||root|||||cpu=20\na|||lab|||||\na|me|||||||\n"
	for _, x := range []struct{ name, part, qos, normal, assoc, queue, ok, no, want string }{
		{name: "CPUs per job", qos: "MaxTRES:cpu=2,mem=16000M", ok: "-c 2 --mem=14000M", no: "-c 4 --mem=14000M", want: "asks for 4 CPUs, but p allows 2 CPUs per job"},
		{name: "tasks times CPUs", qos: "MaxTRES:cpu=2", ok: "-n 2", no: "-n 2 -c 2", want: "4 CPUs"},
		{name: "memory per job", qos: "MaxTRES:mem=16000M", ok: "--mem=16000M", no: "--mem=16G -c 2", want: "16G memory, but p allows 16000M"},
		{name: "memory per CPU adds up", qos: "MaxTRES:mem=16000M", ok: "-c 2 --mem-per-cpu=8000", no: "-c 2 --mem-per-cpu=9000", want: "18000M"},
		{name: "memory by default", qos: "MaxTRES:mem=8000M", ok: "-c 1", no: "-c 2", want: "16000M memory"},
		{name: "memory that adds CPUs", qos: "MaxTRES:cpu=2", ok: "--mem=16000M", no: "--mem=40000M", want: "asks for 3 CPUs"},
		{name: "whole node", qos: "MaxTRES:cpu=2", ok: "-c 1", no: "-c 1 --exclusive", want: "asks for 32 CPUs"},
		{name: "all memory", qos: "MaxTRES:mem=16000M", ok: "-c 1", no: "-c 32 --mem=0", want: "125G"},
		{name: "nodes per job", qos: "MaxTRES:node=1", ok: "-N 1", no: "-N 2", want: "2 nodes"},
		{name: "GPUs per job", qos: "MaxTRES:gres/gpu=1", ok: "--gres=gpu:1", no: "--gres=gpu:v100:2", want: "2 GPUs"},
		{name: "GPUs in total", qos: "MaxTRES:gres/gpu=1", ok: "-G 1", no: "--gpus-per-task=1 -n 2", want: "2 GPUs"},
		{name: "per node", qos: "MaxTRESPerNode:cpu=4", ok: "-N 2 -n 8", no: "-N 2 -n 10", want: "per node"},
		{name: "per person", qos: "MaxTRESPU:cpu=24", ok: "-c 24", no: "-c 25", want: "allows 24 CPUs for one person at once"},
		{name: "per account", qos: "MaxTRESPA:cpu=24", ok: "-c 24", no: "-c 25", want: "one account"},
		{name: "group", qos: "GrpTRES:cpu=24", ok: "-c 24", no: "-c 25", want: "all jobs together"},
		{name: "smallest job", qos: "MinTRES:cpu=2", ok: "-c 2", no: "-c 1", want: "at least 2 CPUs"},
		{name: "CPU minutes", qos: "MaxTRESMins:cpu=120", ok: "-c 2 -t 60", no: "-c 2 -t 61", want: "times minutes"},
		{name: "time of the QOS", qos: "MaxWall:01:00:00", ok: "-t 60", no: "-t 61", want: "longer than the 1 h"},
		{name: "time of the partition", ok: "-t 6:00:00", no: "-t 6:00:01", want: "longer than the 6 h"},
		{name: "submitted", qos: "MaxSubmitPU:5", queue: "RUNNING|p|me|n1\nPENDING|p|me|\nRUNNING|p|bob|n1\n", ok: "-a 1-3", no: "-a 1-4", want: "you already have 2"},
		{name: "no job may run", qos: "MaxJobsPU:1", normal: "MaxJobsPU:0", ok: "-c 1", no: "-c 99", want: "no node"},
		{name: "QOS of the job", normal: "MaxTRES:cpu=2", ok: "-c 2", no: "-c 3", want: "QOS normal allows 2"},
		{name: "partition goes first", qos: "MaxTRES:cpu=4", normal: "MaxTRES:cpu=2", ok: "-c 4", no: "-c 5", want: "p allows 4"},
		{name: "unless the QOS overrides", qos: "MaxTRES:cpu=4", normal: "MaxTRES:cpu=8;Flags:OverPartQOS", ok: "-c 8", no: "-c 9", want: "QOS normal allows 8"},
		{name: "account above", assoc: assocs, ok: "-c 20", no: "-c 21", want: "account lab allows 20"},
		{name: "own account", assoc: "Account|User|MaxTRES|MaxSubmit\na||cpu=9|\na|me|cpu=3|2\n", ok: "-c 3 -a 1-2", no: "-c 4 -a 1-3", want: "your account a allows 3"},
		{name: "partition nodes", part: "MaxNodes=1", ok: "-N 1", no: "-N 2", want: "p allows 1"},
		{name: "partition CPUs", part: "MaxCPUsPerNode=8", ok: "-c 8", no: "-c 9", want: "allows 8 per node"},
		{name: "partition memory", part: "MaxMemPerNode=20000", ok: "-c 2 --mem=20000", no: "-c 2 --mem=20001", want: "20000M per node"},
		{name: "large nodes", ok: "-N 2 -n 2 -c 32 --mem=1G", no: "-N 2 -n 2 -c 40 --mem=1G", want: "only 1 nodes"},
	} {
		c := limitCluster(x.part, x.qos, x.normal, x.assoc, x.queue)
		if bad, _ := judgeLine(c, x.ok); bad != "" {
			t.Errorf("%s: %s must be allowed: %s", x.name, x.ok, bad)
		}
		if bad, _ := judgeLine(c, x.no); !strings.Contains(bad, x.want) {
			t.Errorf("%s: %s gave %q, want %q", x.name, x.no, bad, x.want)
		}
	}
	// An array may be larger than what runs at once: its other tasks wait.
	c := limitCluster("", "MaxTRESPU:cpu=24", "", "", "")
	if bad, notes := judgeLine(c, "-c 4 -a 1-30"); bad != "" || !strings.Contains(notes, "only 6 of the 30") {
		t.Errorf("array over the limit per person: %q, %q", bad, notes)
	}
	// Limits that Slurm does not enforce stop nothing.
	c = limitCluster("", "MaxTRES:cpu=2", "", "", "")
	if bad, _ := judgeLine(c, "-c 1", "SBATCH_PARTITION=none"); !strings.Contains(bad, "no partition none") {
		t.Errorf("the environment must count: %q", bad)
	}
	c.notEnforced = true
	if bad, _ := judgeLine(c, "-c 4"); bad != "" {
		t.Errorf("not enforced: %q", bad)
	}
}

func TestNoWayAroundLimits(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeClient(t, "sbatch", "cat > /dev/null; echo x >> "+log+"; echo 900")
	fakeLimits(t)
	t.Chdir(project(t, map[string]string{
		"group.sh": "#!/bin/bash\n#SBATCH --partition=tiny\n#SBATCH --cpus-per-task=4\n#SBATCH --mem=14000M\ntrue\n",
		"late.sh":  "#!/bin/bash\n#SBATCH -c 2\ntrue\n#SBATCH -c 4\n",
	}))
	ran := func() int { data, _ := os.ReadFile(log); return strings.Count(string(data), "x") }
	for name, f := range map[string]func([]string) error{"run": cmdRun, "submit": cmdSubmit} {
		for _, args := range []string{"group.sh time-course", "--dependency=afterok:5 group.sh", "-c 3 late.sh", "-c4 --wrap=true"} {
			err := f(strings.Fields(args))
			if err == nil || !strings.Contains(err.Error(), "allows 2 CPUs per job") || !strings.Contains(err.Error(), "fits big") && !strings.Contains(args, "-c") {
				t.Errorf("%s %s: %v", name, args, err)
			}
		}
	}
	stdin := func(text string) {
		path := filepath.Join(t.TempDir(), "in")
		os.WriteFile(path, []byte(text), 0o644)
		old := os.Stdin
		os.Stdin, _ = os.Open(path)
		t.Cleanup(func() { os.Stdin = old })
	}
	stdin("#!/bin/bash\n#SBATCH -c 4\ntrue\n")
	if err := cmdSubmit(nil); err == nil || !strings.Contains(err.Error(), "allows 2 CPUs") {
		t.Errorf("a script from standard input: %v", err)
	}
	if ran() != 0 {
		t.Fatalf("sbatch ran %d times", ran())
	}
	stdin("#!/bin/bash\n#SBATCH -c 2\ntrue\n")
	if err := cmdSubmit(nil); err != nil || ran() != 1 {
		t.Errorf("a good script from standard input: %v, ran %d", err, ran())
	}
	if err := cmdRun([]string{"-p", "big", "group.sh"}); err != nil || ran() != 2 {
		t.Errorf("a good job: %v, ran %d", err, ran())
	}
	if err := cmdRun([]string{"late.sh"}); err != nil || ran() != 3 {
		t.Errorf("options after a command do not count: %v", err)
	}
	fakeClient(t, "sacctmgr", "echo down >&2; exit 1")
	if err := cmdRun([]string{"late.sh"}); err == nil || !strings.Contains(err.Error(), "could not be read") || ran() != 3 {
		t.Errorf("unknown limits must stop the job: %v", err)
	}
}

func TestGuardFindsRealSbatch(t *testing.T) {
	fakeClient(t, "sbatch", "true")
	real, _ := exec.LookPath("sbatch")
	guard, err := os.ReadFile("guard/sbatch")
	if err != nil {
		t.Fatal(err)
	}
	fakeClient(t, "sbatch", strings.TrimPrefix(string(guard), "#!/bin/sh\n"))
	if got, err := realSbatch(); err != nil || got != real {
		t.Errorf("got %s, %v, want %s", got, err, real)
	}
}
