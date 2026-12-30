#!/usr/bin/env bash
# Run from a prepared offline acceptance bundle. Never build or relock images.
set -euo pipefail
umask 077
if [[ $# != 3 || ${2:-} != --allow-rewardkit-worker || ${3:-} != --align-solver-user || $EUID == 0 || -n ${DOCKER_HOST:-}${DOCKER_CONTEXT:-} ]]; then
    echo 'Usage: bash tools/run_harbor_live.sh APPROVED_RESULT_DIR --allow-rewardkit-worker --align-solver-user (non-root, local Docker only)' >&2
    exit 2
fi
approved=$(realpath -e -- "$1")
cd "$(dirname -- "$0")/.."
bin=$PWD/tools/offline-docker
py=$approved/venv/bin/python
lock=$PWD/adapters/harbor/testdata/upstream/images.lock.json
[[ -x $py && -S /var/run/docker.sock && $(docker context show) == default ]]
check_inputs() {
    sha256sum -c "$approved/lock.sha256" || return 1
    cmp "$approved/images.lock.json" "$lock" || return 1
    (cd "$bin" && sha256sum -c SHA256SUMS)
}
check_inputs
out=$(mktemp -d "$(dirname -- "$approved")/harbor-XXXXXXXX")
echo "Evidence: $out"
finish() {
    local rc=$?
    check_inputs || rc=1
    if (( rc == 0 )); then
        echo HARBOR_LIVE_ACCEPTANCE_PASS
    else
        echo "HARBOR_LIVE_ACCEPTANCE_FAIL (exit $rc); evidence: $out" >&2
    fi
    exit "$rc"
}
trap finish EXIT
tmp=$(mktemp -d "$(dirname -- "$PWD")/t-XXXXXX")
mkdir "$tmp/home"
# Limit the worker approval to an isolated adapter copy for this run.
mkdir -p "$out/run/adapters" "$out/run/tools"
cp -R adapters/harbor "$out/run/adapters/"
cp tools/diagnose_harbor.py tools/harbor_solver_bind.py tools/prepare_harbor_images.py "$out/run/tools/"
cd "$out/run"
runner=(env -i PATH="$(dirname -- "$py"):$PATH" HOME="$tmp/home" TMPDIR="$tmp"
        LANG=C.UTF-8 PYTHONDONTWRITEBYTECODE=1 GOMAXPROCS=2 HARBOR_PYTHON="$py" nice -n 15)
"${runner[@]}" "$bin/benchmark.test" -test.v -test.count=1 -test.run '^TestHarborBindProfile$' 2>&1 | tee "$out/binding-test.log"
grep -q '^--- PASS: TestHarborBindProfile ' "$out/binding-test.log"
"${runner[@]}" "$py" -B -u tools/harbor_solver_bind.py --approved-lock "$approved/images.lock.json" \
    --host-bin "$bin/hb-host" --out "$out/binding.json" --align-solver-user 2>&1 | tee "$out/binding.log"
"${runner[@]}" "$py" -B -u tools/diagnose_harbor.py --approved-lock "$approved/images.lock.json" \
    --out "$out/diag" --allow-rewardkit-worker 2>&1 | tee "$out/diagnostic.log"
echo '=== Live Harbor conformance and paired comparison ==='
"${runner[@]}" env HB_ACCEPT_FIXED_HOST="$bin/hb-host" HB_TEST_DOCKER=1 HB_TEST_HARBOR_BINDING="$out/binding.json" "$bin/benchmark.test" \
    -test.v -test.count=1 -test.parallel=1 -test.timeout=30m -test.run '^TestHarborContainer$' \
    2>&1 | tee "$out/harbor.log"
grep -q '^--- PASS: TestHarborContainer ' "$out/harbor.log"
