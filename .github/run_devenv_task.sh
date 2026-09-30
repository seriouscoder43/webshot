#!/usr/bin/env bash
set -euo pipefail
log_path=${1:?log path required}
shift
mkdir -p "$(dirname "$log_path")"
devenv "$@" > >(tee -a "$log_path") 2> >(tee -a "$log_path" >&2)
