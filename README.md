# slurm-status

Compact Slurm monitoring for a login node. A single Go binary with no runtime
dependencies beyond the Slurm clients.

```
SLURM  15:51  ·  30 running  0 queued  ·  33 done

RUNNING
  JOBID    NAME             PARTITION     LEFT  MEM        DETAIL
  168445   bf_glasser_adhoc gpu-m     23:00:00  5.2G/task  [............] 0/30 · 30 running

QUEUED
  JOBID    NAME               PARTITION      MEM  WAITING
  168999   cort_betas[1-30]   cpu-m          16G  Priority
```

## Commands

| Command | What it does |
| --- | --- |
| `slurm` | dashboard: running, queued, failures today |
| `slurm q` | queue, one line per job or array task |
| `slurm h [n]` | recent jobs today (default 15) |
| `slurm l [id]` | follow the log of a job or array task; no ID means the newest running job |
| `slurm w [sec]` | live dashboard (default 5 s) |
| `slurm why <id>` | why a job is pending, or how it ended |
| `slurm ps [id] [sec]` | CPUs in use per job, or per task for one job |
| `slurm io <id>` | memory, disk I/O, log growth |
| `slurm eta <id>` | progress and ETA from `[n/N]` in the log |
| `slurm dirs` | which log directories are searched |
| `slurm k <id>` | cancel a job |

### `slurm ps`

`slurm ps` samples twice, then reports per job how many tasks advanced and how
many cores the job holds in total:

```
RUNNING  17:21  ·  60s sample
  JOBID    NAME             PARTITION  TASKS  BUSY     PEAK    CORES
  168445   bf_glasser_adhoc gpu-m         30    30     2.8G     27.4
  168999   cort_betas       cpu-m          0     0        -      0.0
```

The dashboard RUNNING table shows elapsed time, time left, memory used against
the requested memory, and average CPU cores used against the requested cores.
CPU is the lifetime average from `sstat`, so it lags a short spike. It turns
green above 0.4 cores, yellow below 0.4, and red below 0.05.

`slurm ps 168445` drills into one job and lists every task. `BUSY` counts tasks
whose CPU time grew during the sample, which answers whether the array is
working or mostly waiting. Slurm writes `sstat` counters roughly every 30 to 60
seconds, so use at least 60 seconds before concluding that a task is idle.

### Filesystem pressure

The dashboard and `slurm w` show one `FS` line under the header. It reports free
space and inode use for `$HOME`, plus local disk read/write
throughput from `/proc/diskstats`. The measurement is read-only: it writes no
test files. GPFS traffic is network traffic and does not appear in the local
disk rate.

`slurm w` refreshes every 5 s by default. Keys:

- `q` quit, `r` refresh now, `p` pause or resume
- `j`/`k` or arrow keys move the `>` selection between running, queued, and
  failed jobs shown in the table
- `l` show the last log lines, `i` show `slurm io`, `y` show `slurm why` for
  the selected job; press any key to return

The header also shows a `REQ` line with your running tasks, requested CPUs,
and reserved RAM. Colors stay on in watch mode.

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

Ensure `~/bin` is on `PATH` and remove any old `slurm()` function or alias from
`~/.bashrc`.

For the CoBIC cluster, cross-compile from the Mac and copy the binary:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=ppc64le go build -ldflags="-s -w" -o slurm-linux .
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
- `MEM` while running is `MaxRSS` of the batch step from `sstat`, one value per
  shown job. For arrays the dashboard uses the first task; `slurm ps` shows all
  tasks.
- `CORES IN USE` is derived from CPU time growth, not from a live CPU counter.
- `FS` shows `df` usage and `df -i` inode use of `$HOME` and any `FS_PATHS`, then
  local disk throughput over 1 s. `io` is omitted when `/proc/diskstats` is
  unavailable.
- `ETA` comes from `[n/N]` markers in the log. Without markers, `slurm eta` uses
  the `chunk a-b` and `Image n done` lines of the gfb pipeline and fails
  otherwise.
- `slurm io` probes the largest process of that job through `srun --overlap`. If `srun` is blocked,
  it prints `(srun probe unavailable)`.
- If `squeue` or `sacct` fails, the dashboard says so in red and exits with
  status 1 instead of showing zero jobs.
- Pending reasons are printed as Slurm states them.
