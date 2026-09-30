#!/usr/bin/env bash
# Test harness: use the declared probe Pod, filling only per-test capture/endpoints.
set -euo pipefail
cd "$(dirname "$0")/.."
capture=${1:?capture id required}
context=$(python3 -c 'import yaml; print(yaml.safe_load(open("deploy/values/dev.yaml"))["kubeContext"])')
k=(kubectl --context "$context" -n webshot)
web_ip=$("${k[@]}" get service webshotd -o jsonpath='{.spec.clusterIP}')
s3_ip=$("${k[@]}" get service seaweedfs -o jsonpath='{.spec.clusterIP}')
helm --kube-context "$context" -n webshot-system get hooks application > build/dev/test-hooks.yaml
python3 - "$capture" "$web_ip" "$s3_ip" <<'PY' > build/dev/replay.yaml
import sys,yaml
capture,web,objects=sys.argv[1:]
pod=next(d for d in yaml.safe_load_all(open('build/dev/test-hooks.yaml')) if d and d['metadata']['name']=='replay-probe')
pod['metadata'].pop('annotations',None)
pod['spec']['containers'][0]['args']=['--url','http://127.0.0.1:8080/vendor/replaywebpage/replay/'+capture,'--web-ip',web,'--s3-ip',objects]
print(yaml.safe_dump(pod))
PY
"${k[@]}" delete pod replay-probe --ignore-not-found --wait=true >&2
"${k[@]}" create -f build/dev/replay.yaml >&2
trap '"${k[@]}" delete pod replay-probe --ignore-not-found --wait=true >&2' EXIT
if ! "${k[@]}" wait --for=jsonpath='{.status.phase}'=Succeeded pod/replay-probe --timeout=80s >&2; then
  "${k[@]}" logs replay-probe >&2
  exit 1
fi
"${k[@]}" logs replay-probe
