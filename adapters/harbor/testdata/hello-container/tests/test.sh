#!/bin/sh
set -eu
mkdir -p /logs/verifier
python3 -B /tests/test_outputs.py
