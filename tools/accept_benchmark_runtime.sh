#!/bin/sh
set -eu
umask 077
cd "$(dirname "$0")/.."
exec python3 -B tools/accept_benchmark_runtime.py "$@"
