#!/bin/sh
# Stub run command on the host. The task environment is HB_OUT itself.
task=$HB_TASK
harness=$HB_HARNESS
out=$HB_OUT
cp "tasks/$task/task.json" "$out/task.json" || exit 1

# The agent sees only PATH, the model variables and the solver settings.
set -- "PATH=${PATH:-/usr/bin:/bin}" \
  "HB_MODEL_URL=$HB_MODEL_URL" \
  "HB_MODEL_KEY=$HB_MODEL_KEY" \
  "HB_MODEL=$HB_MODEL"
for name in $(env | sed -n 's/^HB_SETTING_\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' | sort); do
  eval "value=\${HB_SETTING_$name}"
  set -- "$@" "HB_SETTING_$name=$value"
done
( cd "$out" && env -i "$@" "$harness/start" ) >"$out/agent.log" 2>&1
code=$?

# Replace anything the agent left under solver_settings.json with what we were given.
rm -rf "$out/solver_settings.json"
{
  printf '{'
  first=1
  for name in $(env | sed -n 's/^HB_SETTING_\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' | sort); do
    eval "value=\${HB_SETTING_$name}"
    escaped=$(printf '%s' "$value" | sed 's/\\/\\\\/g; s/"/\\"/g')
    if [ "$first" = 1 ]; then first=0; else printf ', '; fi
    printf '"%s": "%s"' "$name" "$escaped"
  done
  printf '}\n'
} > "$out/solver_settings.json"

printf '%s' "${HB_SECONDS:-}" > "$out/seconds.txt"
if [ -n "${HB_NO_MODEL:-}" ]; then : > "$out/no_model.txt"; fi
printf 'run: agent exited with %d\n' "$code"
exit "$code"
