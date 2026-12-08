"""Configuration lookup for project and log directories.

The only cluster-specific knowledge is a project root and a list of log
directories. Both come from ``~/.config/slurm-jobstat/config.json`` and can be
overridden per call with ``--project`` or ``$JOBSTAT_PROJECT``.
"""

from __future__ import annotations

import glob
import json
import os
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import List, Optional, Sequence, Tuple

#: Used when a project is configured but no ``log_dirs`` are listed.
DEFAULT_LOG_DIRS: Tuple[str, ...] = ("cluster/slurm/logs", "cluster/logs")

CONFIG_ENV = "JOBSTAT_CONFIG"
PROJECT_ENV = "JOBSTAT_PROJECT"


@dataclass(frozen=True)
class Config:
    project: Optional[Path] = None
    log_dirs: Sequence[Path] = ()


def config_path() -> Path:
    override = os.environ.get(CONFIG_ENV)
    if override:
        return Path(override).expanduser()
    base = os.environ.get("XDG_CONFIG_HOME")
    root = Path(base).expanduser() if base else Path.home() / ".config"
    return root / "slurm-jobstat" / "config.json"


def load_config(path: Optional[Path] = None, project: Optional[str] = None) -> Config:
    """Read the config file, then apply the project override chain."""
    path = path or config_path()
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        data = {}
    except (OSError, ValueError) as error:
        print(f"Ignoring unreadable config {path}: {error}", file=sys.stderr)
        data = {}
    if not isinstance(data, dict):
        data = {}

    project_value = project or os.environ.get(PROJECT_ENV) or data.get("project")
    project_root = Path(str(project_value)).expanduser() if project_value else None

    entries: Tuple[str, ...] = tuple(str(entry) for entry in data.get("log_dirs") or ())
    if not entries and project_root is not None:
        entries = DEFAULT_LOG_DIRS
    log_dirs = tuple(Path(entry).expanduser() for entry in entries)
    return Config(project=project_root, log_dirs=log_dirs)


def log_search_dirs(config: Config) -> List[Path]:
    """Resolve configured log entries to existing directories, in order."""
    patterns: List[str] = []
    for entry in config.log_dirs:
        if entry.is_absolute():
            patterns.append(str(entry))
        elif config.project is not None:
            patterns.append(str(config.project / entry))
    found: List[Path] = []
    for pattern in patterns:
        found.extend(Path(match) for match in glob.glob(pattern))
    directories = [path for path in found if path.is_dir()]
    return list(dict.fromkeys(directories))
