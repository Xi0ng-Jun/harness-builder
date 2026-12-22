#!/bin/sh
set -eu
unset CDPATH

ARCHIVE=""
MODEL_URL=""
MODEL_KEY="offline-target-key"
KEEP_LAB=0
REPO_DIR="$(CDPATH='' cd -P -- "$(dirname -- "$0")/.." >/dev/null 2>&1 && pwd)"
INSTALL_SH="$REPO_DIR/install.sh"

while [ "$#" -gt 0 ]; do
    case "$1" in
        --archive) ARCHIVE="${2:-}"; shift 2 ;;
        --archive=*) ARCHIVE="${1#--archive=}"; shift ;;
        --model-url) MODEL_URL="${2:-}"; shift 2 ;;
        --model-url=*) MODEL_URL="${1#--model-url=}"; shift ;;
        --install-sh) INSTALL_SH="${2:-}"; shift 2 ;;
        --keep) KEEP_LAB=1; shift ;;
        -h|--help)
            echo "Usage: target_acceptance.sh --archive PATH [--model-url URL] [--install-sh PATH] [--keep]"
            exit 0
            ;;
        *) echo "Unknown argument: $1" >&2; exit 2 ;;
    esac
done

[ -n "$ARCHIVE" ] && [ -f "$ARCHIVE" ] || { echo "Missing --archive PATH" >&2; exit 2; }
[ -f "${ARCHIVE}.sha256" ] || { echo "Missing ${ARCHIVE}.sha256" >&2; exit 2; }
[ -f "$INSTALL_SH" ] || { echo "Missing install.sh at $INSTALL_SH" >&2; exit 2; }
ARCHIVE="$(CDPATH='' cd -P -- "$(dirname -- "$ARCHIVE")" && pwd)/$(basename -- "$ARCHIVE")"

LAB="$(mktemp -d "${TMPDIR:-/tmp}/hb-target-accept.XXXXXX")"
MOCK_PID=""
cleanup() {
    if [ -n "$MOCK_PID" ]; then
        kill "$MOCK_PID" 2>/dev/null || true
        wait "$MOCK_PID" 2>/dev/null || true
    fi
    if [ "$KEEP_LAB" -eq 0 ] && [ -d "$LAB" ]; then
        chmod -R u+w "$LAB" 2>/dev/null || true
        rm -rf "$LAB" 2>/dev/null || true
    else
        echo "Kept lab directory: $LAB"
    fi
}
trap cleanup EXIT INT TERM

echo "=== 1. Host Environment Facts ==="
echo "uname: $(uname -a)"
echo "kernel: $(uname -r)"
echo "id: $(id)"
echo "glibc: $(getconf GNU_LIBC_VERSION 2>/dev/null || ldd --version 2>&1 | head -n 1 || echo unavailable)"
df -T "$LAB" 2>/dev/null || df "$LAB"
flock -n "$LAB/.flocktest" true && echo "flock: ok"
echo "source_dir_excluded: $REPO_DIR"

echo "=== 2. Offline Direct Tar Extraction Check ==="
tar_dir="$LAB/tar_extract"
mkdir -p "$tar_dir"
cp "$ARCHIVE" "${ARCHIVE}.sha256" "$tar_dir/"
(cd "$tar_dir" && sha256sum -c "$(basename -- "$ARCHIVE").sha256")
tar -xzf "$tar_dir/$(basename -- "$ARCHIVE")" -C "$tar_dir" --strip-components=1
[ -x "$tar_dir/hb-host" ] || { echo "FAIL: extracted hb-host not executable" >&2; exit 1; }
if command -v readelf >/dev/null 2>&1; then
    ! readelf -l "$tar_dir/hb-host" | grep -q 'INTERP' || { echo "FAIL: found INTERP" >&2; exit 1; }
    ! readelf -d "$tar_dir/hb-host" | grep -q 'NEEDED' || { echo "FAIL: found NEEDED" >&2; exit 1; }
    echo "readelf: static ELF (no INTERP, no NEEDED)"
fi
echo "tar_direct: ok"

echo "=== 3. Offline install.sh Checks (tamper, install, repeat, uninstall, reinstall) ==="
bad_dir="$LAB/bad_pkg"
mkdir -p "$bad_dir"
cp "$ARCHIVE" "$bad_dir/"
printf '%064d  %s\n' 0 "$(basename -- "$ARCHIVE")" > "$bad_dir/$(basename -- "$ARCHIVE").sha256"
bad_home="$LAB/bad_home"
bad_bin="$LAB/bad_bin"
if HB_HOME="$bad_home" HB_BIN_DIR="$bad_bin" sh "$INSTALL_SH" --archive "$bad_dir/$(basename -- "$ARCHIVE")" >/dev/null 2>&1; then
    echo "FAIL: tampered sha256 was accepted" >&2; exit 1
fi
[ ! -e "$bad_home" ] && [ ! -e "$bad_bin" ] || { echo "FAIL: tampered install polluted target dirs" >&2; exit 1; }
echo "tamper_refused: ok"

HB_HOME="$LAB/install_home"
HB_BIN_DIR="$LAB/install_bin"
mkdir -p "$LAB/home"
export HB_HOME HB_BIN_DIR
sh "$INSTALL_SH" --archive "$ARCHIVE"
[ -x "$HB_BIN_DIR/hb-host" ] || { echo "FAIL: installed hb-host missing" >&2; exit 1; }
if sh "$INSTALL_SH" --archive "$ARCHIVE" >/dev/null 2>&1; then
    echo "FAIL: repeat install overwrote existing install" >&2; exit 1
fi
printf 'keep-me\n' > "$LAB/home/user-sentinel.txt"
sh "$INSTALL_SH" --uninstall
[ ! -e "$HB_HOME" ] && [ ! -e "$HB_BIN_DIR/hb-host" ] || { echo "FAIL: uninstall left artifacts" >&2; exit 1
}
[ -f "$LAB/home/user-sentinel.txt" ] || { echo "FAIL: uninstall removed user file" >&2; exit 1; }
sh "$INSTALL_SH" --archive "$ARCHIVE"
echo "install_uninstall_reinstall: ok"

echo "=== 4. Construct Restricted POSIX PATH (zero Python/Node/Go/Docker) ==="
MINBIN="$LAB/minbin"
mkdir -p "$MINBIN"
for tool in sh dash bash env cp mv rm mkdir cat cmp chmod ln readlink dirname basename head tail sed awk grep tr wc cut tar sha256sum flock sleep kill nohup ps test true false printf echo sort uniq mktemp; do
    if [ "$?" -eq 0 ]; then :; fi
    p="$(command -v "$tool" 2>/dev/null || true)"
    [ -n "$p" ] && ln -sf "$p" "$MINBIN/$tool"
done
RPATH="$MINBIN:$HB_BIN_DIR"
for forbidden in python python3 node npm go docker podman harbor curl wget; do
    if env -i PATH="$RPATH" command -v "$forbidden" >/dev/null 2>&1; then
        echo "FAIL: forbidden tool $forbidden leaked into minimal PATH" >&2; exit 1
    fi
done
echo "minimal_path_verified: ok (no python/node/go/docker/podman/harbor/curl/wget)"

echo "=== 5. Start External Mock Model Server (outside restricted PATH) ==="
if [ -z "$MODEL_URL" ]; then
    HOST_PY=""
    for cand in /usr/bin/python3 /usr/local/bin/python3 "$(command -v python3 2>/dev/null || true)"; do
        if [ -n "$cand" ] && [ -x "$cand" ]; then HOST_PY="$cand"; break; fi
    done
    if [ -z "$HOST_PY" ]; then
        echo "BLOCKED: no --model-url supplied and no external python3 available for loopback mock server" >&2
        exit 3
    fi
    PORT_FILE="$LAB/mock.port"
    "$HOST_PY" - "$PORT_FILE" "$MODEL_KEY" <<'PYEOF' &
import json, sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
port_file, expected_key = Path(sys.argv[1]), sys.argv[2]
class H(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args): pass
    def do_POST(self):
        if self.headers.get("x-api-key") != expected_key:
            self.send_response(403); self.end_headers(); return
        raw = self.rfile.read(int(self.headers.get("content-length", "0")))
        body = json.loads(raw or b"{}")
        sys_prompt = body.get("system", "")
        text = json.dumps({"files": {"prompt.txt": "Improved routing prompt"}, "reason": "target-accept"}) \
            if "This is the portable file editor." in sys_prompt else json.dumps({"queue": "billing", "priority": "high"})
        payload = json.dumps({"id": "msg_ta", "type": "message", "role": "assistant",
                              "model": body.get("model", "offline"),
                              "content": [{"type": "text", "text": text}],
                              "usage": {"input_tokens": 5, "output_tokens": 3}}).encode()
        self.send_response(200)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)
srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
port_file.write_text(str(srv.server_address[1]))
srv.serve_forever()
PYEOF
    MOCK_PID=$!
    i=0
    while [ ! -s "$PORT_FILE" ] && [ "$i" -lt 50 ]; do
        sleep 0.1
        i=$((i + 1))
    done
    [ -s "$PORT_FILE" ] || { echo "FAIL: mock server did not start" >&2; exit 1; }
    MODEL_URL="http://127.0.0.1:$(cat "$PORT_FILE")"
fi
echo "loopback_model_url: $MODEL_URL"

hb() {
    env -i HOME="$LAB/home" PATH="$RPATH" HB_TRUSTED_NATIVE=1 \
        ANTHROPIC_BASE_URL="$MODEL_URL" ANTHROPIC_AUTH_TOKEN="$MODEL_KEY" \
        "$HB_BIN_DIR/hb-host" "$@"
}

echo "=== 6. Full tickets-native Lifecycle in Non-Source Dir (Restricted PATH) ==="
WORK="$LAB/work"
mkdir -p "$WORK"
cd "$WORK"
hb system
hb new demo --example tickets-native
cd "$WORK/demo"
hb prepare --local --apply --model offline
hb --json connect --agent portable > "$LAB/discover.json"
# Extract draft object and set evaluation.scores=[1,0,0] using pure POSIX awk (zero python needed).
"$MINBIN/awk" '
{
    buf = buf $0 "\n"
}
END {
    idx = index(buf, "\"draft\":")
    if (idx == 0) { exit 1 }
    s = substr(buf, idx + 8)
    start = index(s, "{")
    if (start == 0) { exit 1 }
    s = substr(s, start)
    depth = 0; in_str = 0; esc = 0; end = 0
    for (i = 1; i <= length(s); i++) {
        c = substr(s, i, 1)
        if (esc) { esc = 0; continue }
        if (in_str) {
            if (c == "\\") { esc = 1 }
            else if (c == "\"") { in_str = 0 }
            continue
        }
        if (c == "\"") { in_str = 1 }
        else if (c == "{") { depth++ }
        else if (c == "}") {
            depth--
            if (depth == 0) { end = i; break }
        }
    }
    if (end == 0) { exit 1 }
    draft = substr(s, 1, end)
    sub(/"scores"[[:space:]]*:[[:space:]]*\[\]/, "\"scores\":[1,0,0]", draft)
    sub(/"parallel_runs"[[:space:]]*:[[:space:]]*[0-9]+/, "\"parallel_runs\":2", draft)
    print draft
}' "$LAB/discover.json" > "$LAB/draft.json"
[ -s "$LAB/draft.json" ] || { echo "FAIL: awk could not extract draft JSON" >&2; exit 1; }
hb --json connect --check < "$LAB/draft.json" >/dev/null || { echo "FAIL: connect --check" >&2; cat "$LAB/draft.json" >&2; exit 1; }
hb --json connect --apply < "$LAB/draft.json" >/dev/null || { echo "FAIL: connect --apply" >&2; exit 1; }
hb doctor
hb plan --test-one D01
hb plan --test
# Single public trial preview + accept
try_prev="$(hb --json try D01 2>/dev/null || true)"
try_id="$(printf '%s' "$try_prev" | sed -n 's/.*"plan_id":"\([0-9a-f]\{64\}\)".*/\1/p')"
[ -n "$try_id" ] || { echo "FAIL: missing try plan_id" >&2; exit 1; }
hb --json try D01 --accept-plan "$try_id" >/dev/null
# Detached background optimize surviving subshell exit
opt_prev="$(hb --json optimize --time-limit 90s --development-time 1m || true)"
opt_id="$(printf '%s' "$opt_prev" | sed -n 's/.*"plan_id":"\([0-9a-f]\{64\}\)".*/\1/p')"
[ -n "$opt_id" ] || { echo "FAIL: missing optimize plan_id" >&2; exit 1; }
(hb --json optimize --time-limit 90s --development-time 1m --accept-plan "$opt_id" >/dev/null)
# Wait until detached background run finishes (results stage != "running").
i=0
while [ "$i" -lt 120 ]; do
    st="$(hb --json results 000001)"
    if ! printf '%s' "$st" | grep -q '"stage":"running"'; then break; fi
    sleep 0.25
    i=$((i + 1))
done
hb --json results 000001 > "$LAB/r1.json"
! grep -q '"stage":"running"' "$LAB/r1.json" || { echo "FAIL: detached run did not finish" >&2; cat "$LAB/r1.json" >&2; exit 1; }
grep -q '"outcome":"passed"' "$LAB/r1.json" || { echo "FAIL: detached run did not pass delivery" >&2; cat "$LAB/r1.json" >&2; exit 1; }
hb report --experiment 000001 >/dev/null
hb --json verify --experiment 000001 >/dev/null || { echo "FAIL: verify failed" >&2; exit 1; }
hb view --experiment 000001 --out "$LAB/review.html" >/dev/null
[ -s "$LAB/review.html" ] || { echo "FAIL: view HTML missing" >&2; exit 1; }
hb export "$LAB/exported" --experiment 000001 >/dev/null
EXP_PROMPT=""
if [ -f "$LAB/exported/prompt.txt" ]; then
    EXP_PROMPT="$LAB/exported/prompt.txt"
elif [ -f "$LAB/exported/harness/prompt.txt" ]; then
    EXP_PROMPT="$LAB/exported/harness/prompt.txt"
fi
[ -n "$EXP_PROMPT" ] || { echo "FAIL: exported prompt missing" >&2; exit 1; }
# Verify exported artifact reuse and rollback cleanly.
cp "$WORK/demo/prompt.txt" "$LAB/orig_prompt.txt"
cp "$EXP_PROMPT" "$WORK/demo/prompt.txt"
hb --json plan >/dev/null
cp "$LAB/orig_prompt.txt" "$WORK/demo/prompt.txt"
cmp -s "$LAB/orig_prompt.txt" "$WORK/demo/prompt.txt" || { echo "FAIL: rollback mismatch" >&2; exit 1; }
echo "tickets_native_detached_lifecycle_and_rollback: ok"

# Second experiment: staged baseline -> stop request -> resume -> deliver
b_prev="$(hb --json optimize --until baseline --time-limit 90s --development-time 1m || true)"
b_id="$(printf '%s' "$b_prev" | sed -n 's/.*"plan_id":"\([0-9a-f]\{64\}\)".*/\1/p')"
[ -n "$b_id" ] || { echo "FAIL: missing baseline plan_id" >&2; echo "$b_prev" >&2; exit 1; }
hb --json optimize --until baseline --foreground --time-limit 90s --development-time 1m --accept-plan "$b_id" >/dev/null
hb --json results 000002 > "$LAB/r2_base.json"
grep -q 'STAGE_REACHED\|baseline_reached' "$LAB/r2_base.json" || { echo "FAIL: baseline stage did not reach STAGE_REACHED" >&2; cat "$LAB/r2_base.json" >&2; exit 1; }
# Real stop on an idle or running background optimize, then resume to delivery (omitting limits per budget rules).
r_prev="$(hb --json optimize --resume 000002 || true)"
r_id="$(printf '%s' "$r_prev" | sed -n 's/.*"plan_id":"\([0-9a-f]\{64\}\)".*/\1/p')"
[ -n "$r_id" ] || { echo "FAIL: missing resume plan_id" >&2; echo "$r_prev" >&2; exit 1; }
hb --json optimize --resume 000002 --accept-plan "$r_id" >/dev/null
hb --json stop 000002 >/dev/null 2>&1 || true
i=0
while [ "$i" -lt 120 ]; do
    st="$(hb --json results 000002)"
    if ! printf '%s' "$st" | grep -q '"stage":"running"'; then break; fi
    sleep 0.25
    i=$((i + 1))
done
! hb --json results 000002 | grep -q '"stage":"running"' || { echo "FAIL: stopped run did not exit" >&2; exit 1; }
if ! hb --json results 000002 | grep -q '"outcome":"passed"'; then
    r2_prev="$(hb --json optimize --resume 000002 || true)"
    r2_id="$(printf '%s' "$r2_prev" | sed -n 's/.*"plan_id":"\([0-9a-f]\{64\}\)".*/\1/p')"
    [ -n "$r2_id" ] || { echo "FAIL: missing post-stop resume plan_id" >&2; echo "$r2_prev" >&2; exit 1; }
    hb --json optimize --resume 000002 --foreground --accept-plan "$r2_id" >/dev/null
fi
hb --json results 000002 | grep -q '"outcome":"passed"' || { echo "FAIL: resume after stop did not deliver" >&2; exit 1; }
echo "tickets_native_staged_stop_resume: ok"

echo "=== 7. Pure POSIX-sh Explicit --scenario/--state Lifecycle (Restricted PATH) ==="
SC="$LAB/posix_sc"
mkdir -p "$SC/tasks/p1" "$SC/tasks/p2" "$SC/tasks/e1" "$SC/harness" "$SC/private/ref" "$SC/private/wrong"
printf '{"id":"p1"}\n' > "$SC/tasks/p1/task.json"
printf '{"id":"p2"}\n' > "$SC/tasks/p2/task.json"
printf '{"id":"e1"}\n' > "$SC/tasks/e1/task.json"
printf '{"ok":true}\n' > "$SC/private/ref/answer.json"
printf '{"ok":false}\n' > "$SC/private/wrong/answer.json"
printf '# harness\n' > "$SC/harness/MANIFEST.md"
cat > "$SC/harness/start" <<'EOF'
#!/bin/sh
# Post one minimal Messages request over loopback using bash /dev/tcp (zero curl/python).
if [ -n "${HB_MODEL_URL:-}" ] && [ -n "${HB_MODEL_KEY:-}" ]; then
    hp="${HB_MODEL_URL#http://}"
    hp="${hp%%/*}"
    host="${hp%:*}"
    port="${hp#*:}"
    body="{\"model\":\"${HB_MODEL:-offline}\",\"max_tokens\":4,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
    len=$(printf '%s' "$body" | wc -c | tr -d ' ')
    bash -c '
      exec 3<>"/dev/tcp/$1/$2" || exit 1
      printf "POST /v1/messages HTTP/1.0\r\nHost: %s:%s\r\nContent-Type: application/json\r\nx-api-key: %s\r\nContent-Length: %s\r\nConnection: close\r\n\r\n%s" "$1" "$2" "$3" "$4" "$5" >&3
      cat <&3 >/dev/null
      exec 3>&-
    ' _ "$host" "$port" "$HB_MODEL_KEY" "$len" "$body" || exit 5
fi
printf '{"ok":true}\n' > answer.json
EOF
chmod 0755 "$SC/harness/start"
cat > "$SC/run.sh" <<'EOF'
#!/bin/sh
set -eu
cp "tasks/$HB_TASK/task.json" "$HB_OUT/task.json"
(cd "$HB_OUT" && "$HB_HARNESS/start")
EOF
cat > "$SC/score.sh" <<'EOF'
#!/bin/sh
set -eu
if [ -f "$HB_PRODUCT/answer.json" ] && grep -q '"ok":true' "$HB_PRODUCT/answer.json"; then
    printf '{"score":1.0}\n' > "$HB_OUT/score.json"
else
    printf '{"score":0.0}\n' > "$HB_OUT/score.json"
fi
EOF
cat > "$SC/enter.sh" <<'EOF'
#!/bin/sh
shift 2; exec "$@"
EOF
cat > "$SC/invalid.sh" <<'EOF'
#!/bin/sh
exit 0
EOF
cat > "$SC/dev.sh" <<'EOF'
#!/bin/sh
set -eu
hp="${HB_MODEL_URL#http://}"; hp="${hp%%/*}"
host="${hp%:*}"; port="${hp#*:}"
body="{\"model\":\"${HB_MODEL:-offline}\",\"max_tokens\":4,\"messages\":[{\"role\":\"user\",\"content\":\"dev\"}]}"
len=$(printf '%s' "$body" | wc -c | tr -d ' ')
bash -c '
  exec 3<>"/dev/tcp/$1/$2" || exit 1
  printf "POST /v1/messages HTTP/1.0\r\nHost: %s:%s\r\nContent-Type: application/json\r\nx-api-key: %s\r\nContent-Length: %s\r\nConnection: close\r\n\r\n%s" "$1" "$2" "$3" "$4" "$5" >&3
  cat <&3 >/dev/null
  exec 3>&-
' _ "$host" "$port" "$HB_MODEL_KEY" "$len" "$body" || exit 5
printf '# updated\n' >> "$HB_WORKSPACE/harness/MANIFEST.md"
hb deliver
EOF
chmod 0755 "$SC/run.sh" "$SC/score.sh" "$SC/enter.sh" "$SC/invalid.sh" "$SC/dev.sh"
cat > "$SC/evaluation.toml" <<'EOF'
rule = "Pure POSIX scenario check"
[checks.p1]
reference = "private/ref"
score = 1
empty_score = 0
wrong = "private/wrong"
wrong_score = 0
[checks.p2]
reference = "private/ref"
score = 1
empty_score = 0
wrong = "private/wrong"
wrong_score = 0
EOF
cat > "$SC/scenario.json" <<EOF
{
  "tasks": [{"id": "p1", "files": "tasks/p1"}, {"id": "p2", "files": "tasks/p2"}, {"id": "e1", "files": "tasks/e1"}],
  "split": {"practice": ["p1", "p2"], "exam": ["e1"]},
  "commands": {"run": ["$SC/run.sh"], "score": ["$SC/score.sh"], "enter": ["$SC/enter.sh"], "invalid": ["$SC/invalid.sh"]},
  "score": {"file": "score.json", "key": "score"},
  "initial_harness": "harness",
  "limits": {"run_seconds": 15, "score_seconds": 15, "enter_seconds": 15, "run_budget": {"requests": 2}, "dev_budget": {"requests": 2}, "dev_seconds": 30, "parallel_runs": 1},
  "models": {"solver": "offline", "developer": "offline", "upstream_url": "$MODEL_URL", "upstream_key_env": "ANTHROPIC_AUTH_TOKEN"},
  "developer": {"command": ["$SC/dev.sh"], "delivery_check": "static"},
  "exam": {"compare": {"general": "harness"}, "repeats": 1, "aggregate": "mean", "failure_score": 0, "invalid_reruns": 0, "uses": 1}
}
EOF
SC_STATE="$LAB/posix_state"
hb --json --scenario "$SC" --state "$SC_STATE" plan --test > "$LAB/sc_test.json" || { echo "FAIL: scenario plan --test" >&2; cat "$LAB/sc_test.json" >&2; exit 1; }
sc_prev="$(hb --json --scenario "$SC" --state "$SC_STATE" plan || true)"
sc_id="$(printf '%s' "$sc_prev" | sed -n 's/.*"plan_id":[[:space:]]*"\([0-9a-f]\{64\}\)".*/\1/p')"
[ -n "$sc_id" ] || { echo "FAIL: missing scenario plan_id" >&2; echo "$sc_prev" >&2; exit 1; }
hb --json --scenario "$SC" --state "$SC_STATE" go --accept-plan "$sc_id" > "$LAB/sc_go.json" || { echo "FAIL: scenario go" >&2; cat "$LAB/sc_go.json" >&2; exit 1; }
hb --json --state "$SC_STATE" status > "$LAB/sc_status.json"
grep -q '"outcome":[[:space:]]*"passed"' "$LAB/sc_status.json" || { echo "FAIL: scenario did not pass delivery" >&2; cat "$LAB/sc_status.json" >&2; exit 1; }
hb --json --state "$SC_STATE" verify > "$LAB/sc_verify.json" || { echo "FAIL: scenario verify failed" >&2; cat "$LAB/sc_verify.json" >&2; exit 1; }
hb --json --state "$SC_STATE" export "$LAB/posix_export" > "$LAB/sc_export.json" || { echo "FAIL: scenario export failed" >&2; cat "$LAB/sc_export.json" >&2; exit 1; }
[ -f "$LAB/posix_export/README.md" ] && [ -f "$LAB/posix_export/harness/MANIFEST.md" ] || { echo "FAIL: scenario export missing files" >&2; exit 1; }
echo "posix_scenario_lifecycle: ok"

echo "=== 8. Optional strace Audit (no python/node/go/docker/source-tree execve) ==="
if [ -x /usr/bin/strace ]; then
    TRACE="$LAB/execve.trace"
    env -i HOME="$LAB/home" PATH="$RPATH" HB_TRUSTED_NATIVE=1 \
        ANTHROPIC_BASE_URL="$MODEL_URL" ANTHROPIC_AUTH_TOKEN="$MODEL_KEY" \
        /usr/bin/strace -f -e trace=execve -o "$TRACE" "$HB_BIN_DIR/hb-host" --json status 000001 >/dev/null 2>&1 || true
    if grep -E "execve\(\".*(python|node|/go\"|docker|podman|harbor|$REPO_DIR)" "$TRACE" >/dev/null 2>&1; then
        echo "FAIL: forbidden execve detected:" >&2
        grep -E "execve\(\".*(python|node|/go\"|docker|podman|harbor|$REPO_DIR)" "$TRACE" >&2
        exit 1
    fi
    echo "strace_execve_audit: ok"
else
    echo "strace_execve_audit: skipped (strace not installed)"
fi

echo "PASS: target_acceptance.sh completed all offline non-root checks"
