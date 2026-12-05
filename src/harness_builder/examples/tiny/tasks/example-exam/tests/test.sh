#!/bin/sh
set -eu
mkdir -p /logs/verifier
reward=0
if printf '%s\n' 'apple,banana,cherry' | cmp -s - /work/answer; then reward=1; fi
printf '%s\n' "$reward" > /logs/verifier/reward.txt
