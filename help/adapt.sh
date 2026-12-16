#!/usr/bin/env bash
set -eu
base="$(cd "$(dirname "$0")" && pwd -P)"
[[ $(pwd -P) = "$(dirname "$base")/manual" ]] || { echo 'Run only from manual.' >&2; exit 1; }
for name in runtime cases grading private project.toml; do
    if [[ -e $name || -L $name ]]; then
        echo "Will not overwrite $name" >&2
        exit 1
    fi
done
mkdir -p runtime/bin grading private/wrong
cp route.py runtime/bin/
install -m755 "$base/route" runtime/bin/route
cp score.py "$base/grade.py" "$base/rules.md" grading/
cp "$base/wrong.json" private/wrong/result.json
for id in D01 D02 H01 H02; do
    split=dev
    if [[ $id == H* ]]; then split=holdout; fi
    mkdir -p "cases/$id/input" "cases/$id/private" "private/$id"
    cp "tickets/$split/$id.txt" "cases/$id/input/ticket.txt"
    cp "answers/$split/$id.json" "cases/$id/private/answer.json"
    cp "answers/$split/$id.json" "private/$id/result.json"
    cp "$base/$id.md" "cases/$id/instruction.md"
done
hb-host connect
