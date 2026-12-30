#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
bin=$PWD/tools/offline-docker
lab=${HB_LAB:-"$HOME/benchmark_runtime_harness/acceptance-env"}
[[ $EUID != 0 && $(uname -sm) == 'Linux x86_64' && $lab == /* ]] || {
    echo 'Requires non-root Linux x86_64 and an absolute HB_LAB' >&2; exit 1;
}
(cd "$bin" && sha256sum -c SHA256SUMS)
mkdir -p "$lab/results"
out=$(mktemp -d "$lab/results/docker-XXXXXXXX")
# Leave room for the lease directory and l/model.sock in Linux sun_path.
tmp=$(mktemp -d "$lab/t-XXXXXX")
[[ $(LC_ALL=C printf %s "$tmp" | wc -c) -le 78 ]] || {
    echo 'Choose a shorter absolute HB_LAB for Unix sockets' >&2; exit 1;
}
echo "Evidence: $out"
mkdir "$tmp/home"
base=(env -i "PATH=$PATH" "HOME=$tmp/home" "TMPDIR=$tmp" LANG=C.UTF-8
      PYTHONDONTWRITEBYTECODE=1 GOMAXPROCS=2 "HB_ACCEPT_FIXED_HOST=$bin/hb-host")
failed=0
check() {
    local binary=$1 filter=$2 expected=$3 log="$out/${3//\//-}.log"
    if "${base[@]}" nice -n 12 "$bin/$binary" -test.v -test.count=1 -test.parallel=1 \
        -test.timeout=15m -test.run "$filter" 2>&1 | tee "$log" &&
        grep -Fq -- "--- PASS: $expected (" "$log" && ! grep -Fq -- '--- SKIP:' "$log"; then
        echo "PASS $expected" | tee -a "$out/summary.txt"
    else
        echo "FAIL $expected" | tee -a "$out/summary.txt"
        failed=1
    fi
}
if [[ ${1:-} == --self-test ]]; then
    check benchmark.test '^TestBenchmarkScriptComparison$' TestBenchmarkScriptComparison
    check benchmark.test '^TestExternalAdapterNoRebuild$' TestExternalAdapterNoRebuild
    exit "$failed"
fi
[[ $# == 0 ]] || { echo 'usage: run.sh [--self-test]' >&2; exit 2; }
[[ -z ${DOCKER_HOST:-} && -z ${DOCKER_CONTEXT:-} && $(docker context show) == default && -S /var/run/docker.sock ]] || {
    echo 'Requires the default local Docker daemon' >&2; exit 1;
}
image=$("${base[@]}" docker image inspect --format '{{.Id}}' python:3.12-bookworm)
[[ $image =~ ^sha256:[0-9a-f]{64}$ ]] || { echo 'Invalid image ID' >&2; exit 1; }
printf 'source=3863bb96cb1139725d3b5bccbc99213382b76789 uid=%s gid=%s image=%s\n' \
    "$EUID" "$(id -g)" "$image" | tee "$out/summary.txt"
base+=(HB_TEST_DOCKER=1 "HB_TEST_DOCKER_IMAGE=$image")
check executor.test '^TestDockerLifecycle$' TestDockerLifecycle
if (( failed )); then echo 'Stopped after lifecycle failure.' >&2; exit 1; fi
check benchmark.test '^TestLiveDockerNonRootOwnershipWorkdirLogsExecScore$' TestLiveDockerNonRootOwnershipWorkdirLogsExecScore
check benchmark.test '^TestBenchmarkProductMatrix$/^docker$' TestBenchmarkProductMatrix/docker
cat "$out/summary.txt"
exit "$failed"
