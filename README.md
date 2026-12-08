# slurm-jobstat

Two small commands for the questions you ask a Slurm queue all day:

- Why is my job pending?
- How much CPU is it actually using?
- How much memory did it reach?
- What is in its log, and where is that log file?

```bash
jobstat                   # table of your queued jobs
jobstat 131025_1          # state, reason, resources, accounting, last 15 log lines
jobstat 131025_1 --watch  # refresh every 10 seconds while queued or running
jobstat 131025_1 --log    # complete log in a pager; q exits
jobstat 131025_1 --follow # follow live output; Ctrl-C stops
```

`inspect-log 131025_1` shows the log tail only. `-f` follows, `-n` sets the
line count.

Standard library only. All numbers come from the Slurm commands on the machine
where `jobstat` runs, so run it on a login node that sees the same cluster as
the jobs.

## Install

```bash
uv tool install git+https://github.com/kylekahraman/slurm-jobstat
# or
pip install --user git+https://github.com/kylekahraman/slurm-jobstat
```

Requires Python 3.8 or newer and `squeue`, `scontrol`, `sstat`, `sacct` on
`PATH`.

On CoBIC the system `python3` is 3.6, so install with the newer project
interpreter:

```bash
~/.conda/envs_ppc/ncwm/bin/python -m pip install --user git+https://github.com/kylekahraman/slurm-jobstat
```

If the console scripts are not on `PATH`, `python -m slurm_jobstat` runs
`jobstat`.

## What the output means

- `REASON` is the pending reason Slurm reports. The tool does not guess a
  cause.
- While the job runs, CPU time and `MaxRSS`/`AveRSS` are batch-step values from
  `sstat`. `sstat` updates periodically, so a short `--watch` interval can show
  zero and then jump.
- `CPU EFFICIENCY` is CPU time divided by elapsed time divided by allocated
  CPUs. `--watch` adds the CPU time delta between two samples, which estimates
  effective cores in use. High CPU time does not prove scientific progress.
- For a finished job the same fields come from `sacct`, while Slurm still
  retains the accounting record.
- For jobs with more than one Slurm task, `sstat` CPU time is an average over
  tasks. Read it together with the printed task count.

## Log lookup order

1. `StdOut` and `StdErr` from `scontrol show job`. This works on any cluster
   with no configuration, because Slurm stores the path each job used.
2. Configured log directories, newest file first, matching the full job ID
   token. Task `1` never matches task `10`.

## Configuration

Optional. Use it when log lookup falls back to directory search, or when jobs
were submitted by older scripts.

`~/.config/slurm-jobstat/config.json`:

```json
{
  "project": "/mnt/hpc/projects/G0066-ncwm_connectivity",
  "log_dirs": [
    "cluster/slurm/logs",
    "data/bids/*/derivatives/*/logs"
  ]
}
```

Relative `log_dirs` entries resolve against `project`, and glob patterns are
allowed. The default when `project` is set and `log_dirs` is absent is
`["cluster/slurm/logs", "cluster/logs"]`.

Override precedence: `--project PATH`, then `$JOBSTAT_PROJECT`, then the config
file. `$JOBSTAT_CONFIG` points at a different config file. `$XDG_CONFIG_HOME`
is respected.

## Exit codes

`0` job found and readable. `1` no queue or accounting record, or no log file.
`2` bad arguments, or an array parent with several tasks, where you must name
the task (`131025_1`). `130` interrupted.

## Development

```bash
uv venv && uv pip install -e .
.venv/bin/python -m unittest discover -s tests -t .
```
