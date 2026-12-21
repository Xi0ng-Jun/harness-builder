#!/bin/sh
# Stub enter command: run its arguments in HB_WORK with the task statement copied in.
if [ "$#" -lt 1 ]; then
  echo 'usage: enter.sh COMMAND [ARG...]' >&2
  exit 2
fi
task=$HB_TASK
work=$HB_WORK
cp "tasks/$task/task.json" "$work/task.json" || exit 1
cd "$work" || exit 1
exec "$@"
