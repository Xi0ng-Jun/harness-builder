#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname -- "$0")/../.."
export HB_LAB=${HB_LAB:-"$HOME/benchmark_runtime_harness/acceptance-env"}
[[ $EUID != 0 && $# == 3 && $2 == --allow-rewardkit-worker && $3 == --align-solver-user ]]
approved=$(realpath -e -- "$1")
[[ $PWD == "$HB_LAB"/probe-* && ! -e .git && $approved == "$HB_LAB"/results/* ]]
sha256sum -c "$approved/lock.sha256"
(cd tools/offline-docker && sha256sum -c SHA256SUMS)
cp -- "$approved/images.lock.json" adapters/harbor/testdata/upstream/images.lock.json
echo "Workspace: $PWD"
docker_status=PASS
harbor_status=PASS
bash tools/offline-docker/run.sh 2>&1 | tee docker.log || docker_status=FAIL
bash tools/run_harbor_live.sh "$approved" "$2" "$3" 2>&1 | tee harbor.log || harbor_status=FAIL
printf 'Docker=%s Harbor=%s logs=%s\n' "$docker_status" "$harbor_status" "$PWD"
[[ $docker_status == PASS && $harbor_status == PASS ]]
echo DOCKER_AND_HARBOR_PASS
