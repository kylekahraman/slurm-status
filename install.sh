#!/usr/bin/env bash
# Link the slurm command into a bin directory on PATH.
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
target=${1:-$HOME/bin}

mkdir -p "$target"
ln -sf "$here/slurm" "$target/slurm"
printf 'Linked %s\n' "$target/slurm"

case ":$PATH:" in
    *":$target:"*) ;;
    *) printf 'Add %s to PATH, for example: export PATH="%s:$PATH"\n' "$target" "$target" ;;
esac

printf 'Remove any old slurm() function or alias from ~/.bashrc so the script is used.\n'
