#!/bin/sh
# Stub score command: compare HB_PRODUCT/answer.json field by field.
task=$HB_TASK
product=$HB_PRODUCT
out=$HB_OUT
fields=$(sed -n 's/^[[:space:]]*"fields"[[:space:]]*:[[:space:]]*//p' "tasks/$task/task.json" | head -n 1)

answer_inner=""
if [ -f "$product/answer.json" ]; then
  if grep -q '"break_scorer"[[:space:]]*:[[:space:]]*true' "$product/answer.json"; then
    echo 'score: failing on purpose' >&2
    exit 2
  fi
  answer_inner=$(tr -d '\n\r' < "$product/answer.json")
  answer_inner=${answer_inner#\{}; answer_inner=${answer_inner%\}}
  answer_inner=$(printf '%s' "$answer_inner" | tr -d ' \t')
fi

fields_inner=${fields#\{}; fields_inner=${fields_inner%\}}
fields_inner=$(printf '%s' "$fields_inner" | tr -d ' \t\r\n')
oldIFS=$IFS
IFS=','
set -- $fields_inner
IFS=$oldIFS
total=0
right_count=0
fields_out=""
first=1
for pair in "$@"; do
  [ -n "$pair" ] || continue
  key=${pair%%:*}
  value=${pair#*:}
  right=false
  case ",$answer_inner," in
    *",$key:$value,"*) right=true ;;
  esac
  total=$((total + 1))
  if [ "$right" = true ]; then right_count=$((right_count + 1)); fi
  if [ "$first" = 1 ]; then first=0; else fields_out="$fields_out, "; fi
  fields_out="$fields_out $key: $right"
done
if [ "$total" -eq 0 ]; then
  score=0
else
  score=$(awk -v r="$right_count" -v t="$total" 'BEGIN { printf "%.17g", r / t }')
fi
json="{\"score\": $score, \"fields\": {$fields_out}}"
printf '%s\n' "$json" > "$out/score.json"
printf 'score: %s\n' "$json"
