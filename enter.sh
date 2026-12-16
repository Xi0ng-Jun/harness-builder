#!/usr/bin/env bash
# Source in Bash; use a separate terminal for each operator.
if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
    echo 'Use: source ./enter.sh manual  (or delegated)' >&2
    exit 1
fi
if [[ ${1-} != manual && ${1-} != delegated ]]; then
    echo 'Choose manual or delegated.' >&2
    return 1
fi
export LAB="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
if [[ ! -s $LAB/.lab-model ]]; then
    echo 'Run setup.sh first.' >&2
    return 1
fi
export LAB_MODEL="$(<"$LAB/.lab-model")"
unset PYTHONHOME PYTHONPATH HB_SITE
source "$LAB/.venv/bin/activate" || return 1
cd "$LAB/$1" || return 1
export HB_SITE="$LAB/site.toml"
export PATH="$LAB/bin:$PATH"
printf 'Lab: %s\nArm: %s\nModel: %s\n' "$LAB" "$1" "$LAB_MODEL"
if [[ ! -f $HB_SITE ]]; then
    echo 'Lab site missing. Complete the host setup first.' >&2
    return 1
fi
hb-host prepare | sed '/^Next:/d'
if [[ ${PIPESTATUS[0]} != 0 ]]; then return 1; fi
echo 'No project created. Use lab-time start once when both terminals are ready.'
