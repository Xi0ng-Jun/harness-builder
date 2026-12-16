#!/usr/bin/env bash
# Run in a fresh extraction directory. Nothing is installed outside it.
set -euo pipefail
umask 077
cd "$(dirname "$0")"
runtime_dir="${1:?Usage: bash setup.sh RUNTIME_DIR MODEL}"
model="${2:?Usage: bash setup.sh RUNTIME_DIR MODEL}"
if [[ ! -d $runtime_dir/claude-code ]]; then
    echo 'Expected an existing claude-code/ under RUNTIME_DIR. Nothing installed.' >&2
    exit 1
fi
for name in manual delegated .venv; do
    if [[ -e $name || -L $name ]]; then
        printf 'Already exists: %s. Use a new directory.\n' "$name" >&2
        exit 1
    fi
done
unset PYTHONPATH PYTHONHOME HB_SITE
python3 -c 'import sys; assert sys.version_info >= (3,12), "Python 3.12+ required"'
sha256sum --check --quiet SHA256SUMS
python3 -m venv .venv
.venv/bin/python -m pip --isolated install --disable-pip-version-check --no-index --no-deps ./*.whl
for arm in manual delegated; do
    cp -R business "$arm"
    cp skills/hb-operator/SKILL.md "$arm/OPERATOR.md"
    cp website/tutorials/connect.md "$arm/CONNECT.md"
done
diff -qr manual delegated
.venv/bin/hb-host prepare --local --runtime-dir "$runtime_dir" --product claude-code --apply | sed '/^Next:/d'
printf '%s\n' "$model" > .lab-model
printf 'Lab: %s\n' "$PWD"
printf 'Two identical business directories are ready. No timer, model calls or experiment yet.\n'
