#!/bin/sh
# Stub invalid-run check: exit 10 with the reason on stdout when the run's
# agent.log says the model was unreachable (unless the run had no model).
log="$HB_RUN/out/agent.log"
if [ -f "$log" ] && grep -q 'model unreachable' "$log" && [ -z "${HB_NO_MODEL:-}" ]; then
  echo 'the model service was unreachable during the run'
  exit 10
fi
exit 0
