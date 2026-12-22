#!/bin/sh
# Cross-account blind-exam isolation check for Harness Builder native.
#
# Runs the exam server as a SECOND Unix account (the grader) and the
# development side as the invoking account, then prints evidence that:
#   1. the two identities differ (uid of each side);
#   2. the grader can read its private store and holdout answers;
#   3. the developer's own read of the grader store / holdout files is refused
#      by the OS (EACCES, "Permission denied");
#   4. (with --run-exam) a full exam completes through the supported CLI and
#      is recorded as "separate-uid", i.e. not the same-user test mode.
# Every EVIDENCE line is meant to be pasted into the acceptance record.
#
# Modes
#   --go-test           run the Go integration test TestExamOSIsolationGated
#                       (needs the Go toolchain and this source tree); it does
#                       all four checks with an offline model.
#   --project DIR       CLI mode against a real, complete owner project DIR
#                       that the grader can qualify (plan --test) with its own
#                       model access.
#
# Options
#   --grader USER       second account (required)
#   --bin PATH          absolute hb-host binary executable by both accounts
#   --runas "CMD"       prefix running a command as USER non-interactively
#                       (default: "sudo -n -u USER --")
#   --work DIR          developer-side work directory (default: mktemp)
#   --run-exam          CLI mode: also optimize the exported project and sit
#                       the exam (uses the developer's model configuration)
#   --dry-run           print the commands without running anything
#
# Requirements: the developer account must be able to connect to the grader's
# unix socket (mode 0660), e.g. be a member of the grader's primary group;
# otherwise use an ssh backend (ssh:USER@host) and record the equivalent
# evidence (`id` and `stat` of the store on the remote side).
# Exit status: 0 only when every check passed; 2 usage; 1 any failed check.
# A missing second account is a FAILURE here, never a skip.
set -eu

GRADER= BIN= RUNAS= WORK= PROJECT= MODE= RUN_EXAM=0 DRY=0
usage() { sed -n '2,37p' "$0" >&2; exit 2; }
while [ $# -gt 0 ]; do
	case "$1" in
	--grader) GRADER=${2:?}; shift 2 ;;
	--bin) BIN=${2:?}; shift 2 ;;
	--runas) RUNAS=${2:?}; shift 2 ;;
	--work) WORK=${2:?}; shift 2 ;;
	--project) PROJECT=${2:?}; MODE=cli; shift 2 ;;
	--go-test) MODE=go; shift ;;
	--run-exam) RUN_EXAM=1; shift ;;
	--dry-run) DRY=1; shift ;;
	-h|--help) usage ;;
	*) echo "unknown argument: $1" >&2; usage ;;
	esac
done
[ -n "$GRADER" ] && [ -n "$MODE" ] || usage
[ -n "$RUNAS" ] || RUNAS="sudo -n -u $GRADER --"

say() { printf '%s\n' "$*"; }
fail() { say "FAIL: $*" >&2; exit 1; }
# run CMD...: execute (or print in --dry-run).
run() { if [ "$DRY" = 1 ]; then say "+ $*"; else "$@"; fi; }
# as CMD...: execute as the grader.
as() { # shellcheck disable=SC2086
	run $RUNAS "$@"; }

DEV_UID=$(id -u)
say "EVIDENCE developer: $(id)"
if [ "$DRY" = 1 ]; then
	say "+ getent passwd $GRADER"
	GRADER_UID=GRADER_UID
else
	getent passwd "$GRADER" >/dev/null || fail "grader account '$GRADER' does not exist"
	# shellcheck disable=SC2086
	GRADER_UID=$($RUNAS id -u) || fail "cannot run commands as $GRADER via '$RUNAS'"
	[ "$GRADER_UID" = "$(id -u "$GRADER")" ] || fail "'$RUNAS' runs as uid $GRADER_UID, not $GRADER"
	[ "$GRADER_UID" != "$DEV_UID" ] || fail "grader and developer share uid $DEV_UID: not isolated"
	# shellcheck disable=SC2086
	say "EVIDENCE grader: $($RUNAS id)"
fi

if [ "$MODE" = go ]; then
	case "$BIN" in /*) ;; *) fail "--bin must be an absolute hb-host path for the grader" ;; esac
	cd "$(dirname "$0")/.."
	run env HB_EXAM_TEST_USER="$GRADER" HB_EXAM_TEST_BIN="$BIN" HB_EXAM_TEST_RUNAS="$RUNAS" \
		CGO_ENABLED=0 go test -count=1 -p 1 -timeout 900s -v -run '^TestExamOSIsolationGated$' .
	[ "$DRY" = 1 ] && { say "DRY RUN: nothing was executed and nothing is verified"; exit 0; }
	say "PASS: go integration test (EVIDENCE lines above are from the test log)"
	exit 0
fi

case "$BIN" in /*) ;; *) fail "--bin must be absolute" ;; esac
[ -d "$PROJECT" ] || [ "$DRY" = 1 ] || fail "--project $PROJECT is not a directory"
[ -n "$WORK" ] || WORK=$( [ "$DRY" = 1 ] && echo /tmp/hbx-dev-DRY || mktemp -d /tmp/hbx-dev-XXXXXX)
SHARED=$( [ "$DRY" = 1 ] && echo /tmp/hbx-shared-DRY || mktemp -d /tmp/hbx-shared-XXXXXX)
run chmod 0777 "$SHARED"
if [ "$DRY" = 1 ]; then PRIV=/tmp/hbx-grader-DRY; say "+ $RUNAS mktemp -d /tmp/hbx-grader-XXXXXX"
else
	# shellcheck disable=SC2086
	PRIV=$($RUNAS mktemp -d /tmp/hbx-grader-XXXXXX)
fi
as chmod 0700 "$PRIV"
cleanup() { [ "$DRY" = 1 ] || { [ -n "${SRV_PID:-}" ] && kill "$SRV_PID" 2>/dev/null; rm -rf "$SHARED"; }; }
trap cleanup EXIT INT TERM

# Stage the owner project for the grader, then remove the staged copy.
run cp -a "$PROJECT" "$SHARED/owner"
run chmod -R a+rX "$SHARED/owner"
as cp -r "$SHARED/owner" "$PRIV/owner"
run rm -rf "$SHARED/owner"
STORE=$PRIV/store SOCK=$SHARED/e.sock TOKEN=$WORK/exam.token
hbg() { as sh -c 'cd "$0" && exec "$@"' "$PRIV/owner" "$BIN" --json "$@"; }
quiet() { if [ "$DRY" = 1 ]; then "$@"; else "$@" >/dev/null; fi; }
json() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }

quiet hbg plan --test
quiet hbg exam-server init --store "$STORE"
if [ "$DRY" = 1 ]; then hbg exam-server pack --store "$STORE" --project "$PRIV/owner"; PACK=PACK
else PACK=$(hbg exam-server pack --store "$STORE" --project "$PRIV/owner" | json pack); fi
[ -n "$PACK" ] || fail "pack failed"
if [ "$DRY" = 1 ]; then hbg exam-server grant --store "$STORE" --pack "$PACK" --uid "$DEV_UID" --uses 1; GRANT=GRANT
else
	OUT=$(hbg exam-server grant --store "$STORE" --pack "$PACK" --uid "$DEV_UID" --uses 1)
	GRANT=$(printf '%s' "$OUT" | json grant)
	(umask 077; printf '%s\n' "$(printf '%s' "$OUT" | json token)" >"$TOKEN")
fi
quiet hbg exam-server export-public --store "$STORE" --pack "$PACK" --out "$SHARED/export" \
	--backend "unix:$SOCK" --grant "$GRANT" --token-file "$TOKEN"
as chmod -R a+rX "$SHARED/export"
if [ "$DRY" = 1 ]; then say "+ $RUNAS $BIN exam-server serve --store $STORE --socket $SOCK &"
else
	# shellcheck disable=SC2086
	$RUNAS "$BIN" exam-server serve --store "$STORE" --socket "$SOCK" &
	SRV_PID=$!
	i=0; while [ ! -S "$SOCK" ]; do i=$((i + 1)); [ $i -lt 100 ] || fail "server did not start"; sleep 0.1; done
fi

say "EVIDENCE grader view of its store:"
as sh -c 'id; stat -c "%A %U:%G %n" "$0" "$0/store" "$0/store/packs" "$0/owner"; ls "$0/store/packs"' "$PRIV"
as sh -c 'test -r "$0/owner" && echo "grader can read its private owner project"' "$PRIV"
say "EVIDENCE developer read attempts (each must be Permission denied):"
for target in "$STORE" "$STORE/packs/$PACK/meta.json" "$PRIV/owner"; do
	if [ "$DRY" = 1 ]; then say "+ ls $target  # expect Permission denied"; continue; fi
	if ERR=$(ls "$target" 2>&1); then fail "developer could read $target"; fi
	case "$ERR" in *"Permission denied"*) say "EVIDENCE denied: $ERR" ;; *) fail "unexpected error for $target: $ERR" ;; esac
done

if [ "$RUN_EXAM" = 1 ]; then
	run cp -r "$SHARED/export" "$WORK/dev"
	hbd() { run sh -c 'cd "$0" && exec "$@"' "$WORK/dev" env -u HB_EXAM_SAME_USER_TEST "$BIN" --json "$@"; }
	if [ "$DRY" = 1 ]; then hbd optimize --exam; ID=PLAN
	else ID=$(hbd optimize --exam | json plan_id); fi
	quiet hbd optimize --exam --foreground --accept-plan "$ID" || true
	if [ "$DRY" = 1 ]; then hbd exam; else
		PREVIEW=$(hbd exam | json plan_id || true)
		[ -z "$PREVIEW" ] || hbd exam --accept-plan "$PREVIEW" >/dev/null 2>&1 || true
		RESULT=$(hbd results)
		say "EVIDENCE results: $RESULT"
		printf '%s' "$RESULT" | grep -q '"isolation":"separate-uid"' || fail "exam not recorded as separate-uid"
	fi
fi
if [ "$DRY" = 1 ]; then say "DRY RUN: nothing was executed and nothing is verified"; exit 0; fi
say "PASS: cross-account isolation evidence collected"
