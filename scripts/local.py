#!/usr/bin/env python3
"""Host-only kind/image plumbing. Helmfile owns all application resources."""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess

ROOT = Path(__file__).resolve().parent.parent
os.chdir(ROOT)
STATE = Path('build/dev')
STATE.mkdir(parents=True, exist_ok=True)
# kind shells out to Docker. Scope its socket selection to this child process.
wrapper = (STATE / 'tools').resolve()
wrapper.mkdir(exist_ok=True)
search = os.pathsep.join(p for p in os.get_exec_path() if Path(p).resolve() != wrapper)
docker = shutil.which('docker', path=search)
import shlex
if docker:
    (wrapper / 'docker').write_text('#!/usr/bin/env bash\nexec ' + shlex.quote(docker) + ' --host unix:///run/docker.sock "$@"\n')
    (wrapper / 'docker').chmod(0o755)
child_env = dict(os.environ, PATH=str(wrapper) + os.pathsep + search)
DOCKER = [docker, '--host', 'unix:///run/docker.sock']
# Dev context is declared in values; no context inferred from the user's current one.
import yaml
context = yaml.safe_load(Path('deploy/values/dev.yaml').read_text())['kubeContext']
if not context.startswith('kind-'):
    raise SystemExit('dev kubeContext must identify a kind cluster')
cluster = context.removeprefix('kind-')
NODE = cluster + '-control-plane'

def run(*args):
    subprocess.run(args, check=True, env=child_env)

def output(*args):
    return subprocess.check_output(args, text=True, env=child_env)

def node_output(*args):
    return output(*DOCKER, 'exec', NODE, *args)

def space(path):
    if shutil.disk_usage(path).free < 12 * 1024**3:
        raise SystemExit(path + ': at least 12 GiB free required; see docs/workflows.md')

def build():
    space('/nix/store')
    space('/tmp')
    directory = Path('build/images')
    directory.mkdir(parents=True, exist_ok=True)
    expression = """
      let p = ((import ./devenv/flake_shim.nix).outputs {
        lockFile = ./devenv.lock; root = toString ./.;
      }).packages.x86_64-linux;
      in [p.webshotdImage p.capturedImage p.egressdImage p.postgresImage
          p.seaweedfsImage p.migrateImage p.fixturesImage p.replayprobeImage p.verifyImage]
    """
    pending = directory / 'paths.pending.json'
    try:
        with pending.open('w') as f:
            subprocess.run(['nix', 'build', '--impure', '--out-link', str(directory / 'result'),
                            '--json', '--expr', expression], check=True, stdout=f)
        pending.replace(directory / 'paths.json')
    finally:
        pending.unlink(missing_ok=True)

def create():
    if cluster not in output('kind', 'get', 'clusters').splitlines():
        source = Path('deploy/cluster/kind.yaml').read_text()
        (STATE / 'kind.yaml').write_text(source.replace('REPLACE_SECCOMP_DIRECTORY', str(ROOT / 'deploy/security')))
        run('kind', 'create', 'cluster', '--name', cluster, '--config', str(STATE / 'kind.yaml'))
def prepare():
    create()
    free = int(node_output('df', '--output=avail', '-B1', '/var/lib/containerd').splitlines()[-1])
    if free < 12 * 1024**3:
        raise SystemExit('node requires 12 GiB free before image imports')
    node_id = output(*DOCKER, 'inspect', '-f', '{{.Id}}', NODE).strip()
    cache = STATE / ('loaded-' + node_id + '.json')
    loaded = json.loads(cache.read_text()) if cache.exists() else {}
    def tags():
        rows = node_output('ctr', '--namespace', 'k8s.io', 'images', 'list').splitlines()[1:]
        return {r.split()[0]: r.split()[2] for r in rows}
    current = tags()
    images = {}
    for result in json.loads(Path('build/images/paths.json').read_text()):
        archive = result['outputs']['out']
        name = Path(archive).name.split('-', 1)[1].removesuffix('.tar.gz')
        tag = 'docker.io/webshot/' + name + ':local'
        if archive not in loaded or current.get(tag) != loaded[archive]:
            run('kind', 'load', 'image-archive', '--name', cluster, archive)
            current = tags()
        digest = current.get(tag, '')
        if not digest.startswith('sha256:'):
            raise SystemExit('missing image digest: ' + tag)
        loaded[archive] = digest
        reference = 'docker.io/webshot/' + name + '@' + digest
        run(*DOCKER, 'exec', NODE, 'ctr', '--namespace', 'k8s.io', 'images', 'tag', '--force', tag, reference)
        images[name] = reference
    for path, content in [(cache, json.dumps(loaded, indent=2)),
                          (STATE / 'images.json', json.dumps(images, indent=2)),
                          (STATE / 'images.yaml', yaml.safe_dump({'images': images}))]:
        pending = path.with_suffix('.pending')
        pending.write_text(content + '\n')
        pending.replace(path)

def clean(apply):
    current = set(json.loads(Path("build/dev/images.json").read_text()).values())
    pods = json.loads(output("kubectl", "--context", context, "get", "pods", "-A", "-o", "json"))
    for pod in pods["items"]:
        for key in ("containers", "initContainers", "ephemeralContainers"):
            current.update(c["image"] for c in pod["spec"].get(key, []))
    containers = json.loads(node_output("crictl", "ps", "-a", "-o", "json"))["containers"]
    used = {c["imageRef"] for c in containers}
    images = json.loads(node_output("crictl", "images", "-o", "json"))["images"]
    aliases = set(node_output("ctr", "-n", "k8s.io", "images", "ls", "-q").splitlines())
    removed = 0
    for image in images:
        refs = set(image["repoTags"] + image["repoDigests"])
        owned = any(r.startswith("docker.io/webshot/") for r in refs)
        if not owned or image["id"] in used or current.intersection(refs):
            continue
        if not all(r.startswith(("docker.io/webshot/", "docker.io/library/import-")) for r in refs):
            continue
        # CRI normalizes these names, but its removal leaves containerd's raw
        # import aliases behind. Those aliases retain the entire image closure.
        imports = sorted(r.removeprefix("docker.io/library/") for r in refs
                         if r.startswith("docker.io/library/import-")
                         and r.removeprefix("docker.io/library/") in aliases)
        print("Obsolete dev image:", image["id"], flush=True)
        if apply:
            subprocess.run([*DOCKER, "exec", NODE, "crictl", "rmi", image["id"]], check=True)
            if imports:
                subprocess.run([*DOCKER, "exec", NODE, "ctr", "-n", "k8s.io", "images", "rm", *imports], check=True)
        removed += 1
    print(f"{'Removed' if apply else 'Would remove'} {removed} obsolete dev images.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['build', 'create', 'prepare', 'delete', 'clean'])
    parser.add_argument('--apply', action='store_true', help='remove obsolete project images during clean')
    args = parser.parse_args()
    if args.action != 'build' and not docker:
        raise SystemExit('docker executable not found')
    if args.action == 'build': build()
    elif args.action == 'create': create()
    elif args.action == 'prepare': prepare()
    elif args.action == 'delete': run('kind', 'delete', 'cluster', '--name', cluster)
    else: clean(args.apply)

if __name__ == '__main__':
    main()
