"""Allow ``python -m slurm_jobstat`` where console scripts are not on PATH."""

import sys

from .cli import main_status

if __name__ == "__main__":
    sys.exit(main_status())
