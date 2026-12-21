#!/usr/bin/env bash
# Build the slurm binary and link it into a bin directory on PATH.
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
target=${1:-$HOME/bin}

( cd "$here" && go build -o slurm . )
mkdir -p "$target"
ln -sf "$here/slurm" "$target/slurm"
printf 'Linked %s\n' "$target/slurm"

case ":$PATH:" in
    *":$target:"*) ;;
    *) printf 'Add %s to PATH, for example: export PATH="%s:$PATH"\n' "$target" "$target" ;;
esac
