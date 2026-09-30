#!/usr/bin/env python3
"""Offline render and rejection checks for the deployment's security boundaries."""
import copy
import json
from pathlib import Path
import subprocess
import tempfile
import tomllib
import yaml

ROOT = Path(__file__).resolve().parent.parent

def merge(a, b):
    for key, value in b.items():
        if isinstance(value, dict) and isinstance(a.get(key), dict):
            merge(a[key], value)
        else:
            a[key] = copy.deepcopy(value)
    return a

def render(chart, values, valid=True):
    with tempfile.NamedTemporaryFile(mode='w', suffix='.yaml') as f:
        yaml.safe_dump(values, f)
        f.flush()
        result = subprocess.run(['helm', 'template', chart, str(ROOT / 'deploy/charts' / chart), '-f', f.name], capture_output=True, text=True)
    if not valid:
        assert result.returncode != 0, 'unsafe configuration rendered successfully'
        return []
    if result.returncode:
        raise RuntimeError(result.stderr)
    return [d for d in yaml.safe_load_all(result.stdout) if d]

def named(objects, kind, name):
    return next(d for d in objects if d['kind'] == kind and d['metadata']['name'] == name)

images = {name: 'example/' + name + '@sha256:' + 'a' * 64 for name in
          ['webshotd', 'captured', 'egressd', 'verify-isolation', 'migrate', 'postgres', 'seaweedfs', 'fixtures', 'replayprobe']}
for mode in ['dev', 'prod']:
    values = merge(yaml.safe_load((ROOT / 'deploy/values/common.yaml').read_text()),
                   yaml.safe_load((ROOT / ('deploy/values/' + mode + '.yaml')).read_text()))
    values['images'] = images.copy()
    values['kubeContext'] = 'review-' + mode
    values['verification']['blocked'] = ['database.example:5432', 'objects.example:443']
    foundation = render('foundation', values)
    initialization = render('initialization', values)
    application = render('application', values)
    config = named(foundation, 'ConfigMap', 'webshot-config')['data']
    configs = {k: tomllib.loads(v) for k, v in config.items()}
    assert 'pg_capture_meta_db_dsn' not in configs['webshot.toml']
    for key, prop in json.loads((ROOT / 'deploy/charts/foundation/values.schema.json').read_text())['properties']['application']['properties'].items():
        if prop['type'] == 'integer' and key in configs['webshot.toml']:
            assert type(configs['webshot.toml'][key]) is int, 'TOML integer became float: ' + key
    generation = configs['capture.toml']['generation']
    admission = named(foundation, 'ValidatingAdmissionPolicy', 'webshot-capture-generation')
    assert generation in admission['spec']['validations'][0]['expression']
    for deployment in ['webshotd', 'egressd']:
        pod = named(application, 'Deployment', deployment)['spec']['template']['spec']
        assert pod['automountServiceAccountToken'] is False
        for container in pod['containers']:
            assert container['securityContext']['allowPrivilegeEscalation'] is False
            assert container['securityContext']['readOnlyRootFilesystem'] is True
            assert container['securityContext']['capabilities']['drop'] == ['ALL']
    for job in [d for d in initialization + application if d['kind'] == 'Job']:
        assert 0 < job['spec']['activeDeadlineSeconds'] <= 600
        assert job['spec']['backoffLimit'] == 0
        assert 'helm.sh/hook' not in job['metadata'].get('annotations', {})
    assert not any(d['kind'] == 'Secret' and d['metadata'].get('namespace') == 'webshot-capture' for d in foundation)
    if mode == 'prod':
        assert not any(d['kind'] == 'Secret' for d in foundation), 'production credentials must stay external'
        assert not any(d.get('metadata', {}).get('name') in ['postgres', 'seaweedfs', 'fixtures'] for d in foundation)
    changed = copy.deepcopy(values)
    changed['images']['captured'] = 'example/captured@sha256:' + 'b' * 64
    replacement = named(render('foundation', changed), 'ConfigMap', 'webshot-config')['data']['capture.toml']
    assert tomllib.loads(replacement)['generation'] != generation
    for mutate in [lambda v: v['images'].update(captured='example/captured:latest'),
                   lambda v: v['capture'].update(cpu=0),
                   lambda v: v['credentials'].update(application=''),
                   lambda v: v.update(kubeContext=''),
                   lambda v: v['verification'].update(blocked=[]),
                   lambda v: v['application'].update(https_only=False)]:
        bad = copy.deepcopy(values)
        mutate(bad)
        render('foundation', bad, valid=False)
    print(mode + ': renders and rejection checks passed')
