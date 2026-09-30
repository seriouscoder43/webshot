"""Bounded Kubernetes Job entrypoint; pgmigrate owns the migration history."""
from pathlib import Path
import subprocess
import sys

credentials = Path('/migration')
if sys.argv[1:] == ['--dev']:
    admin = (credentials / 'admin-dsn').read_text().strip()
    for name in ['capture', 'shared']:
        exists = subprocess.check_output(['psql', admin, '-Atc',
            "SELECT 1 FROM pg_database WHERE datname='" + name + "'"], text=True).strip()
        if not exists:
            subprocess.run(['psql', admin, '-v', 'ON_ERROR_STOP=1', '-c',
                'CREATE DATABASE ' + name], check=True)
for schema, key in [('capture_meta_db', 'capture-dsn'), ('shared_state_db', 'shared-dsn')]:
    dsn = (credentials / key).read_text().strip()
    if not dsn:
        raise SystemExit('empty migration credential: ' + key)
    subprocess.run(['pgmigrate', '-d', '/share/webshot/sql/schema/' + schema,
                    '-c', dsn, '-t', 'latest', 'migrate'], check=True)
