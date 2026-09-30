#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
go vet ./...
CGO_ENABLED=1 go test -race -tags integration ./... "$@"
context=$(python3 -c 'import yaml; print(yaml.safe_load(open("deploy/values/dev.yaml"))["kubeContext"])')
helmfile -e dev -l name=application sync --include-needs
pids=()
stop() { kill "${pids[@]}" 2>/dev/null || true; }
trap stop EXIT
kubectl --context "$context" -n webshot port-forward service/webshotd 8080:8080 8081:8081 >build/dev/test-webshot-forward.log 2>&1 &
pids+=("$!")
kubectl --context "$context" -n webshot port-forward service/seaweedfs 8333:8333 >build/dev/test-s3-forward.log 2>&1 &
pids+=("$!")
python3 - <<'PY'
import pathlib,socket,time
for port in [8080,8081,8333]:
    for attempt in range(100):
        try:
            with socket.create_connection(('127.0.0.1',port),.1): break
        except OSError: time.sleep(.1)
    else: raise SystemExit('port forward did not become ready: '+str(port))
s=pathlib.Path('config/dev.toml').read_text().replace('http://seaweedfs:8333','http://127.0.0.1:8333').replace('/credentials/secdist.json',str(pathlib.Path('secret/test_secdist.json').resolve()))
for name in ['capture', 'shared']:
    path=pathlib.Path('build/dev/'+name+'-dsn').resolve()
    path.write_text('postgresql://postgres@localhost/'+name)
    s=s.replace('/credentials/'+name+'-dsn',str(path))
pathlib.Path('build/dev/test.toml').write_text(s)
PY
for pid in "${pids[@]}"; do kill -0 "$pid"; done
CGO_ENABLED=1 go test -race -tags integration,browserintegration ./integration -run Browser -timeout 15m "$@" -args -browser-config "$PWD/build/dev/test.toml"
