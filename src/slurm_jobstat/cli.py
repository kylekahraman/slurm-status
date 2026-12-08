"""Inspect a Slurm job's state, resources, and log files.

Two commands share this module:

    jobstat [JOBID]      one-line table of your queue, or full job detail
    inspect-log JOBID    log tail, follow, or the complete log

Only the standard library is used. All numbers come from the Slurm commands on
the machine where the command runs, so it must run on a login node that sees
the same cluster as the jobs.
"""

from __future__ import annotations

import argparse
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import time
from typing import Optional, Sequence

from .config import Config, load_config, log_search_dirs


def run(*args: str) -> Optional[subprocess.CompletedProcess[str]]:
    if shutil.which(args[0]) is None:
        print(f"Required command not found: {args[0]}", file=sys.stderr)
        return None
    return subprocess.run(args, text=True, capture_output=True, check=False)


def slurm_job(job_id: str) -> dict[str, str]:
    result = run("scontrol", "show", "job", "-o", job_id)
    if result is None or result.returncode:
        return {}
    fields: dict[str, str] = {}
    for key, value in re.findall(r"([A-Za-z][A-Za-z0-9_]*)=([^ ]*)", result.stdout):
        fields[key] = value
    return fields


def expand_log_template(value: str, fields: dict[str, str], job_id: str) -> Optional[Path]:
    if not value or value.upper() in {"N/A", "NONE", "UNKNOWN"}:
        return None
    array_id = fields.get("ArrayJobId", job_id.split("_", 1)[0])
    task_id = fields.get("ArrayTaskId", job_id.split("_", 1)[1] if "_" in job_id else "")
    replacements = {
        "%j": fields.get("JobId", job_id.split("_", 1)[0]),
        "%A": array_id,
        "%a": task_id,
        "%x": fields.get("JobName", ""),
    }
    for token, replacement in replacements.items():
        value = value.replace(token, replacement)
    if "%" in value:
        return None
    return Path(value)


def fallback_logs(job_id: str, directories: Sequence[Path]) -> list[Path]:
    # Match the complete job ID token; task 1 must never match task 10.
    pattern = re.compile(rf"(?<!\d){re.escape(job_id)}(?!\d)")
    matches: list[Path] = []
    for directory in directories:
        for suffix in (".out", ".err"):
            matches.extend(
                path for path in directory.glob(f"*{suffix}")
                if pattern.search(path.name) and path.is_file()
            )
    return sorted(set(matches), key=lambda path: path.stat().st_mtime, reverse=True)


def resolve_logs(job_id: str, fields: dict[str, str], config: Config) -> list[Path]:
    paths: list[Path] = []
    for key in ("StdOut", "StdErr"):
        path = expand_log_template(fields.get(key, ""), fields, job_id)
        if path is not None and path.is_file():
            paths.append(path)
    if paths:
        return list(dict.fromkeys(paths))
    return fallback_logs(job_id, log_search_dirs(config))


def inspect(args: argparse.Namespace, config: Config) -> int:
    fields = slurm_job(args.job_id)
    paths = resolve_logs(args.job_id, fields, config)
    if not paths:
        print(f"No log found for {args.job_id}.")
        print("Tried Slurm StdOut/StdErr, then the configured log directories.")
        return 1

    if args.follow:
        os.execvp("tail", ["tail", "-n", str(args.lines), "-F", *map(str, paths)])
    if getattr(args, "full", False):
        if sys.stdout.isatty() and shutil.which("less"):
            pager = subprocess.Popen(["less", "-R", "+G"], stdin=subprocess.PIPE, text=True)
            try:
                for path in paths:
                    pager.stdin.write(f"\n--- {path.name} ---\n")
                    with path.open(errors="replace") as stream:
                        shutil.copyfileobj(stream, pager.stdin)
                pager.stdin.close()
            except BrokenPipeError:
                pass
            return pager.wait()
        for path in paths:
            print(f"\n--- {path.name} ---", flush=True)
            with path.open(errors="replace") as stream:
                shutil.copyfileobj(stream, sys.stdout)
        return 0
    for path in paths:
        print(f"\n--- {path} ---")
        result = run("tail", "-n", str(args.lines), str(path))
        if result is None:
            return 127
        if result.returncode:
            print(result.stderr.rstrip(), file=sys.stderr)
            return result.returncode
        print(result.stdout, end="")
    return 0


def seconds(value: str) -> Optional[float]:
    try:
        days = 0
        if "-" in value:
            day_part, value = value.split("-", 1)
            days = int(day_part)
        parts = [float(part) for part in value.split(":")]
        total = sum(part * 60**index for index, part in enumerate(reversed(parts)))
        return days * 86400 + total
    except (ValueError, TypeError):
        return None


def readable_memory(value: str) -> str:
    match = re.fullmatch(r"([0-9.]+)([KMGTPE]?)", value, re.IGNORECASE)
    if not match:
        return value or "unavailable"
    unit = match.group(2).upper()
    exponent = " KMGTPE".index(unit) if unit else 0
    gib = float(match.group(1)) * 1024**exponent / 1024**3
    return f"{gib:.2f} GiB"


def live_stats(job_id: str) -> dict[str, str]:
    result = run("sstat", "-P", "-n", "-j", f"{job_id}.batch",
                 "--format=JobID,AveCPU,MaxRSS,AveRSS")
    if result is None or result.returncode or not result.stdout.strip():
        return {}
    values = result.stdout.strip().splitlines()[0].split("|")
    return dict(zip(("JobID", "AveCPU", "MaxRSS", "AveRSS"), values))


def accounting(job_id: str) -> dict[str, str]:
    result = run(
        "sacct", "-n", "-P", "-j", job_id,
        "--format=JobID,State,ElapsedRaw,AllocCPUS,TotalCPU,MaxRSS,AveRSS,ExitCode",
    )
    if result is None or result.returncode:
        return {}
    rows = [line.split("|") for line in result.stdout.splitlines() if line.strip()]
    by_id = {row[0]: row for row in rows}
    task_ids = sorted({
        row[0] for row in rows
        if re.fullmatch(rf"{re.escape(job_id)}_\d+", row[0])
    }) if "_" not in job_id else []
    if len(task_ids) > 1:
        return {"ambiguous": ", ".join(task_ids)}
    actual_id = task_ids[0] if task_ids else job_id
    exact = by_id.get(actual_id) or by_id.get(f"{actual_id}.batch")
    batch = by_id.get(f"{actual_id}.batch")
    if exact is None:
        return {}
    keys = ("JobID", "State", "ElapsedRaw", "AllocCPUS", "TotalCPU", "MaxRSS", "AveRSS", "ExitCode")
    record = dict(zip(keys, exact))
    if batch is not None:
        batch_fields = dict(zip(keys, batch))
        for key in ("MaxRSS", "AveRSS"):
            if not record.get(key) and batch_fields.get(key):
                record[key] = batch_fields[key]
    return record


def queue_rows(job_id: Optional[str] = None) -> Optional[str]:
    """Queue lines, or ``None`` when this machine has no Slurm client."""
    if shutil.which("squeue") is None:
        return None
    command = ["squeue", "-h", "--me", "-o", "%i|%T|%R|%P|%N|%M|%l|%C|%m"]
    if job_id:
        command = ["squeue", "-h", "-j", job_id, "-o", "%i|%T|%R|%P|%N|%M|%l|%C|%m"]
    result = run(*command)
    if result is None:
        return ""
    if result.returncode:
        print(result.stderr.rstrip(), file=sys.stderr)
        return ""
    return result.stdout.strip()


def show_logs(job_id: str, fields: dict[str, str], config: Config) -> None:
    paths = resolve_logs(job_id, fields, config)
    if not paths:
        print("LOG: no output/error file found in Slurm or the configured log directories")
        return
    for path in paths:
        print(f"\n--- {path} (last 15 lines) ---")
        result = run("tail", "-n", "15", str(path))
        if result and result.returncode == 0:
            print(result.stdout, end="")
        elif result:
            print(result.stderr.rstrip(), file=sys.stderr)


def status(args: argparse.Namespace, config: Config) -> int:
    if args.log or args.follow:
        if not args.job_id:
            print("Provide a job ID: jobstat JOBID --log or --follow", file=sys.stderr)
            return 2
        return inspect(argparse.Namespace(
            job_id=args.job_id, lines=80, follow=args.follow, full=args.log,
        ), config)
    if not args.job_id:
        rows = queue_rows()
        if rows is None:
            print("No Slurm client here: squeue was not found. Run jobstat on a login node.",
                  file=sys.stderr)
            return 127
        print("JOBID|STATE|REASON|PARTITION|NODE|ELAPSED|TIME_LIMIT|CPUS|MEMORY")
        if rows:
            print(rows)
        else:
            print("No queued jobs.")
        return 0

    job_id = args.job_id
    previous_cpu: Optional[float] = None
    previous_sample_time: Optional[float] = None
    first_sample = True
    while True:
        queued = queue_rows(job_id)
        if queued is None:
            print("No Slurm client here: squeue was not found. Run jobstat on a login node.",
                  file=sys.stderr)
            return 127
        fields = slurm_job(job_id)
        active = bool(queued)
        row = queued.splitlines()[0].split("|") if queued else []
        live = live_stats(job_id) if active else {}
        acct = accounting(job_id) if not active else {}
        sample_time = time.monotonic()
        print("\n" + "=" * 72)
        if row:
            reason = fields.get("Reason", row[2] if row[1] == "PENDING" else "None")
            print(f"JOB {row[0]}  STATE {row[1]}  REASON {reason}")
            print(f"PARTITION {row[3]}  NODE {row[4]}  ELAPSED {row[5]}  LIMIT {row[6]}")
        elif acct:
            if acct.get("ambiguous"):
                print(f"Array parent {job_id} has multiple tasks ({acct['ambiguous']}); use jobstat JOBID_TASK.")
                return 2
            print(f"JOB {job_id}  STATE {acct.get('State', '?')}  EXIT {acct.get('ExitCode', '?')}")
            elapsed_raw = acct.get("ElapsedRaw", "")
            print(f"ELAPSED {elapsed_raw}s  ALLOCATED CPUS {acct.get('AllocCPUS', '?')}")
        else:
            print(f"JOB {job_id}: no queued or retained accounting record")
            return 1

        cpus = fields.get("NumCPUs", row[7] if len(row) > 7 else acct.get("AllocCPUS", "?"))
        memory = fields.get("MinMemoryNode", fields.get("MinMemoryCPU", row[8] if len(row) > 8 else "?"))
        limit = fields.get("TimeLimit", row[6] if len(row) > 6 else "?")
        tasks = int(fields.get("NumTasks", "1") or "1")
        cpu_text = live.get("AveCPU", "") if active else acct.get("TotalCPU", "")
        rss = live if active else acct
        elapsed_seconds = seconds(row[5]) if row else seconds(acct.get("ElapsedRaw", ""))
        cpu_seconds = seconds(cpu_text) if cpu_text else None
        cpus_num = int(cpus) if str(cpus).isdigit() else None
        efficiency = None
        aggregate_cpu_seconds = cpu_seconds * (tasks if active else 1) if cpu_seconds is not None else None
        if aggregate_cpu_seconds is not None and elapsed_seconds and cpus_num:
            efficiency = 100 * aggregate_cpu_seconds / (elapsed_seconds * cpus_num)
        print(f"REQUESTED/ALLOCATED CPUS {cpus}  REQUESTED MEMORY {memory}  TIME LIMIT {limit}  TASKS {tasks}")
        if cpu_text:
            effective_cores = aggregate_cpu_seconds / elapsed_seconds if aggregate_cpu_seconds is not None and elapsed_seconds else None
            print(f"CUMULATIVE CPU TIME {cpu_text}  EFFECTIVE CORES {effective_cores:.2f}" if effective_cores is not None else f"CUMULATIVE CPU TIME {cpu_text}")
        else:
            print("CUMULATIVE CPU TIME unavailable")
        if efficiency is not None:
            print(f"CPU EFFICIENCY {efficiency:.1f}% (CPU time / elapsed time / allocated CPUs)")
        if elapsed_seconds and cpus_num:
            print(f"ALLOCATED CPU-HOURS {elapsed_seconds * cpus_num / 3600:.2f}")
        if rss.get("MaxRSS") or rss.get("AveRSS"):
            print(f"BATCH STEP RSS: peak {readable_memory(rss.get('MaxRSS', ''))}, "
                  f"average {readable_memory(rss.get('AveRSS', ''))}")
        if active and args.watch:
            if cpu_seconds is not None and previous_cpu is not None:
                delta = max(0.0, (cpu_seconds - previous_cpu) * tasks)
                wall_delta = max(0.001, sample_time - (previous_sample_time or sample_time))
                print(f"CPU SINCE PRIOR SAMPLE {delta:.1f}s / {wall_delta:.1f}s observed interval = {delta / wall_delta:.2f} average cores")
                print("sstat updates can be periodic; short intervals may show zero then a later jump.")
            elif cpu_seconds is not None:
                print("CPU interval delta starts with the next sample")
            previous_cpu = cpu_seconds
            previous_sample_time = sample_time
        elif active:
            print("Use --watch to inspect CPU activity between snapshots.")
        if first_sample or not args.watch or not active:
            show_logs(job_id, fields, config)
        if not active or not args.watch:
            return 0
        first_sample = False
        time.sleep(args.interval)


def _status_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="jobstat",
        description="Show a Slurm job's state, pending reason, resource use, and log tail.",
    )
    parser.add_argument("job_id", nargs="?", help="job ID or array task ID such as 131025_1")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--watch", action="store_true", help="refresh every N seconds while queued/running")
    modes.add_argument("--log", action="store_true", help="open complete logs; q exits the pager")
    modes.add_argument("-f", "--follow", action="store_true", help="follow live logs; Ctrl-C stops following")
    parser.add_argument("--interval", type=int, default=10, help="watch interval in seconds (default: 10)")
    parser.add_argument("--project", metavar="PATH",
                        help="project root for log search (default: $JOBSTAT_PROJECT or the config file)")
    return parser


def _inspect_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="inspect-log",
        description="Show, follow, or page through the log file of a Slurm job.",
    )
    parser.add_argument("job_id", help="job ID or array task ID such as 131025_1")
    parser.add_argument("-f", "--follow", action="store_true", help="follow the log")
    parser.add_argument("-n", "--lines", type=int, default=80, help="lines to show (default: 80)")
    parser.add_argument("--project", metavar="PATH",
                        help="project root for log search (default: $JOBSTAT_PROJECT or the config file)")
    return parser


def main_status(argv: Optional[Sequence[str]] = None) -> int:
    parser = _status_parser()
    args = parser.parse_args(argv)
    if args.interval < 1:
        parser.error("--interval must be positive")
    config = load_config(project=args.project)
    try:
        return status(args, config)
    except KeyboardInterrupt:
        return 130


def main_inspect(argv: Optional[Sequence[str]] = None) -> int:
    parser = _inspect_parser()
    args = parser.parse_args(argv)
    if args.lines < 1:
        parser.error("--lines must be positive")
    config = load_config(project=args.project)
    try:
        return inspect(args, config)
    except KeyboardInterrupt:
        return 130
