# slurm-status

Watch many Slurm jobs without typing Slurm commands. A single Go binary for the
login node, with no runtime dependencies beyond the Slurm clients.

```
SLURM  19:17  ·  10 running  0 queued  ·  24 h: 236 done, 34 failed
FS  bic_flash 36% (1.2T free, ino 38%)
REQ  10 tasks · 10 cpus · 120.0G RAM reserved

  RUNNING
  JOBID    NAME               PARTITION     ELAPSED       LEFT  MEM         CPU     DETAIL
  198647   upd_ml_alpha       16GBSppc         6:03      53:57  10.5G/12G   0.7/1   bic-svhpcppc02
  198638   upd5_bb_multi      16GBSppc         6:06      53:54  5.2G/12G    0.7/1   [###.....] 2/5 · 3 run
```

## Commands

| Command | What it does |
| --- | --- |
| `slurm` | dashboard: running, queued, recent failures |
| `slurm q` | queue, one line per job or array task |
| `slurm h [n]` | last jobs of the last 24 hours, one line per array (default 15) |
| `slurm c` | completed jobs of the last 24 hours, with time and memory used |
| `slurm f` | failed jobs of the last 24 hours, with the error from the log |
| `slurm t <id>` | time per task and subject of an array, slowest first |
| `slurm l [id]` | follow the log of a job or array task; no ID means the newest running job |
| `slurm w [sec]` | live view with logs, array tasks and cancel (default 5 s) |
| `slurm why <id>` | why a job is pending, or how it ended |
| `slurm ps [id] [sec]` | CPUs in use per job, or per task for one job |
| `slurm eff [id]` | how much of the reserved CPU and memory jobs really used, and what to change |
| `slurm io <id>` | memory, disk I/O, log growth |
| `slurm eta <id>` | progress and ETA from `[n/N]` in the log |
| `slurm free` | free nodes, and the limits of every partition |
| `slurm dirs` | which log directories are searched |
| `slurm k <id>` | cancel a job |
| `slurm run ...` | `sbatch` that remembers the command |
| `slurm run` | put a job together step by step |
| `slurm rerun <id>` | run the failed tasks of such a job again |
| `slurm check ...` | look for reasons why a job must fail |
| `slurm wait <id>` | wait for jobs to end, then say what failed and why |
| `slurm shell ...` | shell on a compute node; takes `srun` options such as `--mem=16G` |
| `slurm shell <id>` | shell on the node of a running job |

### `slurm ps`

`slurm ps` samples twice, then reports per job how many tasks advanced and how
many cores the job holds in total:

```
RUNNING  17:21  ·  60s sample
  JOBID    NAME             PARTITION  TASKS  BUSY     PEAK    CORES
  168445   bf_glasser_adhoc gpu-m         30    30     2.8G     27.4
  168999   cort_betas       cpu-m          0     0        -      0.0
```

The dashboard shows memory used against the requested memory and average CPU
cores used against the requested cores. For an array, `MEM` is the task that
uses the most and `CPU` the mean over its running tasks. Memory turns yellow at
75 % of the request and red at 90 %. CPU is the average since the start, so it
lags a short spike. It is green from 0.4 cores, yellow below, and red below
0.05. `ELAPSED` and `LEFT` belong to the task with the least time left.
`ending` in the `CPU` column means the work is over, but Slurm has not closed the
job yet, so there is nothing left to measure.

`slurm ps 168445` drills into one job and lists every task. `BUSY` counts tasks
whose CPU time grew during the sample, which answers whether the array is
working or mostly waiting. Slurm writes `sstat` counters roughly every 30 to 60
seconds, so use at least 60 seconds before concluding that a task is idle.

### Live view

`slurm w` keeps the job list on screen and refreshes it in the background.
The lists fill the height of the window. From 150 columns on, a panel on the
right shows the selected job: its note, memory and time, the whole error, CPU use
with advice for ended jobs, and the end of its log. On the title of a section it
shows statistics, such as the most common errors. Of failed jobs, the list shows
the newest one per error; `+ more` opens the rest. Folded sections and the width
of the panel are remembered in `~/.local/state/slurm-status/view.json`. `TASKS` is done of all for
running arrays, and failed of all that ended for failed ones.

| Key | Action |
| --- | --- |
| up/down or `j`/`k`, `g`/`G` | move, jump to the first or last job |
| `tab`, `shift+tab` | next or previous section |
| `space` | fold the section, or open it again |
| left/right on a section title | close or open the section |
| `J`, `K` | scroll the panel; so does the wheel over it |
| `<`, `>`, `=` | make the list smaller, larger, or normal; or drag the line |
| `/` | show only jobs whose name or ID contains a text; `esc` clears it |
| `enter` | open an array's tasks, or the log of a single job |
| `s` | on the task screen: slowest tasks first |
| `l` | follow the log; `up` scrolls back, `G` follows again |
| `y`, `i`, `u` | `slurm why`, `slurm io` or `slurm eff` for the selected job |
| `x` | cancel the job, array or task, after a `y` |
| `n` | put a new job together; see [Submit and rerun](#submit-and-rerun) |
| `f` | nodes and partitions; the panel shows who runs what on a node |
| `S` | shell on a compute node, in the default partition |
| `?` | all keys, in a pop-up |
| `R` | run the failed tasks again, after a `y`; needs `slurm run` |
| `r`, `p` | refresh now, pause |
| `m` | turn the mouse off to select text outside a log, or on again |
| `esc`, `q` | back, quit |

The mouse works too: click a job to select it and once more to open it, click a
section title to fold it, scroll with the wheel, and go back with a right click.
The parts of the top bar jump to a section, the nodes or the disk space. The
hints in the last line and the buttons of a question can be clicked, and a click
on the log at the right opens it in full. `y`, `i`, `u` and `?` open a pop-up that `esc` or a click outside closes.

Drag over a log, in full or at the right, to select text. It is copied when you
let go, if the terminal allows it. Drag past the top or bottom of the full log to
scroll, and to the right edge to take the rest of a line that is cut off. `esc`
removes the mark. Elsewhere, most terminals still select text while `shift` or `option` is held.

The log view follows the end of the log, and its title says when the job last
wrote to it. Errors are red.

| Key | Action |
| --- | --- |
| `/`, then `n`, `N` | search, then go to the older or newer match |
| `e` | go to the error before this line |
| `[`, `]` | log of the job or task above or below in the list |
| `w` | wrap long lines |
| `o` | open the whole file in `less` |
| `c` | copy the path, if the terminal allows it |

Each section shows five jobs. `enter` or a click on `+ 3 more` shows the rest,
and a filter searches all of them.

If the binary is replaced while the view is open, the view restarts itself with
the new version and keeps the selection, the folds and the filter.

Below the queue it lists the failed and the successful jobs of the last 24
hours, newest first, with one line per array. A failure shows the error from its
log: the last exception, else the last line that sounds like one. Jobs with the
same error stand together under it. For an array
this is the error of the task that failed last. When a job leaves the queue, the
bottom line says so and the terminal bell rings.

The task screen of an array groups the tasks by state and shows the subject,
time, memory and, for running tasks, CPU use and node of each. An overview below
sums up the array, and on a section title the panel lists the longest tasks and
those with the most memory. The subject is
the first `sub-...` label, or a code such as `ml160216`, at the start of the
task's log. The estimate of the time to go assumes that the other tasks take the
median time.

A `~` marks the median time of an array's tasks. `used 5.2G of 12G` is the
highest `MaxRSS` against the request of that task.

If Slurm stops answering, the last known queue stays on screen with the error
in red.

### Submit and rerun

`slurm run` takes the same arguments as `sbatch` and prints the same answer:

```bash
slurm run --array=1-29%8 cluster/slurm/job.sh --freq-band alpha
slurm rerun 198437        # only the tasks that failed
slurm rerun 198437_11     # only this task
```

Without arguments, `slurm run` opens a form, as does `n` in the live view.
Choose a script of the project or an earlier submission. Memory, time, CPUs and
partition are rows of values: click one, step with left/right, or type your own.
White values come from the script, yellow ones are your change, and `ctrl+u`
undoes it. The form shows what finished tasks of the same name needed in the last
24 hours, and `ctrl+l` asks for that with some to spare. It shows the exact
command, and submits only after a `y`. An earlier submission
keeps its environment. `CAN IT RUN?` compares the job with the rules of
the partition, as listed under [Limits](#limits).
Slurm may accept a job that breaks them and never start it. If another
partition takes the job as it is, `ctrl+f` chooses it. Arguments may be quoted, but variables are not expanded.

Slurm 20.11 keeps neither the command nor the environment of a job, so
`slurm run` saves both, with the directory, in
`~/.local/state/slurm-status/jobs`. Only you can read these files, and they are
deleted after 30 days. Variables whose name looks like a secret are saved by
name only; a rerun takes their value from the current shell.

A rerun uses the script and code as they are now, so fix the error first. Options
such as `--mem=32G` or `--time=02:00:00` replace those of the first run. It
leaves out `--dependency`, because the first run had already started. Jobs
started with plain `sbatch` cannot be rerun. To cover them as well, add
`alias sbatch='slurm run'` to `~/.bashrc`.

### Check before submitting

`slurm check` takes the arguments of `sbatch` and looks for reasons why the job
must fail, without running it. Without a script it checks only the options.
`slurm submit` is `slurm run` with this check: it submits nothing if it finds a
problem. The check covers:

- bash syntax, and files that the script sources from the submit directory
- all [limits](#limits)
- project modules and names that the Python code imports but that do not exist,
  such as after an incomplete upload
- packages missing from the Python environment that the script names

It reads code with `checker.py` and imports nothing, so it takes about two
seconds. It reports only what is certain. Imports inside functions or `try`
blocks, and values that a command produces, are not followed.

### Limits

Slurm accepts a job that asks for more than a limit allows, and then never
starts it (`QOSMaxCpuPerJobLimit`). `slurm run`, `slurm submit` and
`slurm rerun -y` refuse such a job, say which limit it breaks, and name
partitions that take it as it is. They compare the job with:

- the partition: time, nodes, CPUs and memory per node, memory per CPU, node size
- the QOS of the partition and of the job, and your account with those above it:
  CPUs, memory, nodes and GPUs per job, per node, per person, per account and for
  the whole group, the smallest job, CPU minutes, time, and jobs submitted
- the highest array index

They count as Slurm does: options before `SBATCH_` variables before the script,
tasks times CPUs, the default memory, and the CPUs that Slurm adds for much
memory. A job that must only wait for your other jobs is not refused. If Slurm does not
tell its limits, nothing is submitted.

### Guard plain sbatch

An alias does not reach scripts or `ssh host sbatch ...`. This puts a guard
before the real `sbatch` on `PATH`, which passes every job to `slurm submit`:

```bash
ln -s ~/slurm-status/guard/sbatch ~/.local/bin/sbatch
```

Check with `ssh host 'command -v sbatch'`. A call of `/usr/bin/sbatch` still goes
around it. Only an administrator can close that, with the flag `DenyOnLimit` on
each QOS.

### For scripts and agents

| Command | Output |
| --- | --- |
| `slurm guide` | a prompt that explains the partitions, their rules and the workflow, from live Slurm data |
| `slurm wait [-t sec] <id>...` | blocks until the jobs end, then states, causes and logs; exit status 1 if anything failed |
| `slurm f --brief [id]...` | every failed task, grouped by error, with code line and log |
| `slurm t --brief <id>` | counts, times, and the subjects of tasks that are not done |
| `slurm q --brief` | queue and ended jobs, one line for each array, with memory, CPU use and notes |
| `slurm eff [id]` | CPU and memory use with advice; without ID, the jobs of the last day by idle CPU time |
| `slurm rerun <id> --plan` | what a rerun would submit, and its problems |
| `slurm l --path <id>` | path of the log |
| `slurm l --tail <n> [--grep <text>] <id or path>` | end of the log without repetitions and old progress bars |

A note such as `slurm submit --comment="try lag 3" job.sh` appears in
`slurm w` when the job is selected, so you can see what an agent is doing.

`slurm wait` returns early when a job can never start, or when the first three
tasks of an array all failed. `q`, `f`, `t` and `free` also take `--json`.

### Free nodes and limits

`slurm free` lists the partitions by the nodes they share, with the maximum
time, the memory per CPU, all waiting jobs and what one person may use at once.
Below that it shows the free CPUs and memory of every node and how many of your
jobs run there. Free memory is what Slurm has not promised to a job yet.

### Load on Slurm

The dashboard makes four Slurm calls in parallel, however many jobs there are.
The live view calls `squeue` at every refresh. It repeats `sacct` and `sstat`
every 30 seconds, or when a job starts or ends.

### Filesystem pressure

The `FS` line reports free space and inode use for `$HOME`. The live view adds
local disk throughput from `/proc/diskstats`. The measurement writes no files.
GPFS traffic is network traffic and does not appear in the local disk rate.

Set `FS_PATHS` in the config to choose other paths (colon-separated):

```
FS_PATHS=/mnt/hpc:/mnt/gitannex:/scratch
```

## Install

```bash
git clone https://github.com/kylekahraman/slurm-status
cd slurm-status
./install.sh            # builds slurm and symlinks it into ~/bin
```

Building needs Go 1.26 or newer. Ensure `~/bin` is on `PATH` and remove any old `slurm()` function or alias from
`~/.bashrc`.

For the CoBIC cluster, cross-compile from the Mac and copy the binary:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=ppc64le go build -trimpath -ldflags="-s -w" -o slurm-linux .
```

No cluster internet access is needed. Replace the file behind the `slurm`
symlink with the binary.

## Log lookup order

`slurm l` finds a log in this order:

1. `StdOut`, then `StdErr`, from `scontrol show job`. Slurm stores the path each
   job actually used, so this works for any project without configuration.
2. The same path with `%A`, `%a`, `%j`, `%x` expanded to a glob, for array jobs
   submitted with a template such as `logs/%A_%a.out`.
3. Configured directories, newest file first.
4. The usual log directories of the project the job was submitted from, then of
   your other jobs of the last 7 days. `sacct` still knows these after
   `scontrol` has forgotten the job.

## Configuration

Optional. Step 1 usually resolves the log, so configure this only when Slurm no
longer retains the record.

`~/.config/slurm-status/config`:

```
LOG_DIRS=~/proj/logs:~/proj/output/logs/gb_runs
```

`SLURM_LOG_DIRS` overrides the file, `SLURM_STATUS_CONFIG` points at another
file. Defaults, checked relative to the current directory and the binary
location:

```
./logs  ./output/logs  ./cluster/slurm/logs
<repo>/output/logs/*  <repo>/output/logs  <repo>/cluster/slurm/logs
```

Glob patterns are allowed. `slurm dirs` prints what is actually searched.

## What the numbers are

- `LEFT` is the time limit remaining, as Slurm reports it.
- `MEM` while running is `MaxRSS` from `sstat`, which Slurm updates every 30 to
  60 seconds.
- `CORES IN USE` is derived from CPU time growth, not from a live CPU counter.
- `FS` shows `df` usage and `df -i` inode use of `$HOME` or `FS_PATHS`.
- `ETA` comes from `[n/N]` markers in the log. Without markers, `slurm eta` uses
  the `chunk a-b` and `Image n done` lines of the gfb pipeline and fails
  otherwise.
- `slurm io` probes the largest process of that job through `srun --overlap`. If `srun` is blocked,
  it prints `(srun probe unavailable)`.
- If `squeue` or `sacct` fails, the dashboard says so in red and exits with
  status 1 instead of showing zero jobs.
- Pending reasons are printed as Slurm states them.
