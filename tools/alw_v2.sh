#!/usr/bin/env bash
# Run from an isolated checkout with the existing lab Python and original ALW data.
set -euo pipefail
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
rev=$(git -C "$repo" rev-parse --short=10 HEAD)
root=${HB_ALW_ROOT:-/localdata/$(id -un)}
base=${HB_V2_BASELINE:-$root/hb-alw-dsh-formal-01}
run=${HB_V2_RUN:-$root/hb-alw-research-$rev}
python=${HB_LAB:?Set HB_LAB to the directory containing .venv}/.venv/bin/python
export PYTHONPATH="$repo/src" PYTHONDONTWRITEBYTECODE=1
unset HB_SITE
hb=("$python" -P -m harness_builder --scenario "$run/scenario" --state "$run/state")

case ${1:-} in
    start|resume)
        : "${ANTHROPIC_BASE_URL:?Set the model service URL}" "${ANTHROPIC_AUTH_TOKEN:?Set the model service token}"
        printf 'Code: %s\nRun: %s\n' "$rev" "$run"
        if [[ $1 == start ]]; then
            if [[ -e $run || -L $run ]]; then
                echo 'Existing run. Inspect status, then use resume or choose a fresh HB_V2_RUN.' >&2
                exit 1
            fi
            "$python" -P "$repo/tools/prepare_alw_research.py" --v2 "$base" "$run"
        fi
        [[ -f $run/scenario/scenario.json ]] || { echo "No prepared scenario in $run" >&2; exit 1; }
        # go checks the exact approved plan and qualifies the scorer before detaching.
        exec "${hb[@]}" go --exam --detach
        ;;
    status|results|verify|report|stop) exec "${hb[@]}" "$1" ;;
    log) exec tail -n 35 "$run/state/go.log" ;;
    *) echo 'Usage: bash tools/alw_v2.sh start|status|log|results|report|verify|resume|stop' >&2; exit 2 ;;
esac
