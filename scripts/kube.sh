#!/usr/bin/env bash
# Development task entrypoints; Helmfile owns rollout.
set -euo pipefail
cd "$(dirname "$0")/.."
mode=${1:?dev or prod required}
action=${2:?action required}
[[ $mode == dev || $mode == prod ]] || exit 2
case "$action" in
  up)
    if [[ $mode == dev ]]; then python3 scripts/local.py build; python3 scripts/local.py prepare; fi
    helmfile -e "$mode" sync
    if [[ $mode == dev ]]; then python3 scripts/local.py clean --apply; fi
    ;;
  migrate) helmfile -e "$mode" -l name=initialization sync --include-needs ;;
  status) helmfile -e "$mode" status ;;
  logs)
    context=$(helmfile -e "$mode" build | python3 -c 'import sys,yaml; print(next(yaml.safe_load_all(sys.stdin))["kubeContext"])')
    kubectl --context "$context" -n webshot logs -l app=webshotd --tail=100
    kubectl --context "$context" -n webshot logs -l app=egressd --tail=100
    ;;
  down)
    [[ $mode == dev ]] || { echo 'Production teardown requires an explicit drained maintenance operation.' >&2; exit 1; }
    python3 scripts/local.py delete ;;
  *) echo 'actions: up down status logs migrate' >&2; exit 2 ;;
esac
