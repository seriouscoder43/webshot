#!/usr/bin/env bash
set -euo pipefail
scripts/kube.sh dev up
scripts/test.sh
