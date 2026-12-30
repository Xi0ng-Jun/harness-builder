# Harbor External Process Benchmark Adapter (`adapters/harbor`)

`adapters/harbor` is a standalone external process adapter package (`schema = 1`,
`id = "harbor"`, `source = "adapted"`, `capabilities = ["workspace", "docker", "offline", "replayable"]`)
for running containerized single-container Linux Harbor tasks under Harness Builder's
Universal Benchmark Runtime without modifying `internal/harborimport` (which intentionally
continues to refuse Docker tasks for native file-case conversion).

> **Provenance (`source = "adapted"`)**: `./score` is Harness Builder's stdlib-only adapted
> offline Harbor verifier runner. `./official` is the independent conformance oracle backed by
> pinned upstream **`harbor==0.24.0`** (`harbor.models.task.task.Task`,
> `harbor.verifier.verifier.Verifier`, `harbor.models.trial.paths.TrialPaths`, and
> `harbor.trial.artifact_handler.ArtifactHandler`) operating directly on the untouched
> `private/<task_id>/raw_task/` directory. `./official` never imports `harbor_spec.py`, never
> reads `resolved_task.json`, and fails closed with `HARBOR_OFFICIAL_UNAVAILABLE` whenever
> `harbor==0.24.0` is missing or mismatched.

## Pinned `harbor==0.24.0` Official Oracle Requirement

`./official` locates `harbor==0.24.0` via `HB_HARBOR_PYTHON`, `HARBOR_PYTHON`, or the current
Python interpreter (`sys.executable`):

```sh
uv venv /tmp/hb-harbor024-venv
uv pip install --python /tmp/hb-harbor024-venv/bin/python harbor==0.24.0
HARBOR_PYTHON=/tmp/hb-harbor024-venv/bin/python python3 -B -m unittest discover -s adapters/harbor -p 'test_*.py' -v
```

If `harbor` cannot be imported or `harbor.__version__ != "0.24.0"`, `./official` exits non-zero
with `{"error":{"code":"HARBOR_OFFICIAL_UNAVAILABLE","reason":"..."}}` on stderr.

## `0700` Grader-Exclusive Scratch Isolation (No `0777` Bind Mounts)

`prepare`, `score`, and `official` never use `0755`, `0777`, or `0666` host permissions and
never bind-mount world-writable host directories into containers:

- Every grading run allocates a `0700` subdirectory under `HB_GRADER_SCRATCH` (defaulting to
  `${TMPDIR:-/tmp}/hbharbor-uid<uid>/`, verified `0700` and owned by `os.getuid()`).
- All scratch subdirectories use `0700` and all staged files use `0600` (`mode & 0o077 == 0`
  throughout the entire grading window).
- Container execution uses `docker create` -> `docker cp` (workspace/artifacts & `/tests` IN)
  -> `docker start -a` -> `docker cp` (`/logs/verifier` OUT into `0700` scratch) ->
  `docker inspect` -> `docker rm -f`, supporting non-root container users (such as `agent` or
  `1000:1000`) without relaxing host directory permissions.
- The `execution` report returned by both `./score` and `./official` is populated strictly from
  actual `docker inspect` output (`Image`, `Config.WorkingDir`, `Config.User`,
  `Config.Entrypoint`, `Config.Cmd`, `Config.Env`, `HostConfig.NetworkMode`).

## Prebuilt Image Lock Requirement (`images.lock.json`)

To preserve deterministic offline execution and read-only `plan` previews, `adapters/harbor`
**never** invokes `docker build` or `docker pull` during `prepare`, `score`, or `official`.
Every containerized Harbor task (including separate verifier `tests/Dockerfile` images) must
resolve to an immutable `sha256:<64hex>` image ID via `images.lock.json` (or digest-pinned
`docker_image = "repo/img@sha256:<64hex>"` when no `Dockerfile` is present).

## Preparing and Locking Images (Separate from Acceptance)

Image preparation and locking is an explicit, standalone step and is never
performed by acceptance tests, `prepare`, `score`, or `official`:

```sh
# Use an isolated checkout and a unique namespace on a dedicated Docker host.
# Preview only: no Docker calls, builds or writes. Review the proposed tags.
python3 -B tools/prepare_harbor_images.py --source adapters/harbor/testdata/upstream --namespace hb-review-123
# Build the images and write a candidate lock. Review it before acceptance.
python3 -B tools/prepare_harbor_images.py --source adapters/harbor/testdata/upstream --namespace hb-review-123 --apply

# Or lock already-loaded local images without building
python3 -B tools/prepare_harbor_images.py --source adapters/harbor/testdata/upstream --no-build --apply
```

When BuildKit cannot reach a package index, download the verifier wheels on a
Linux host matching the target architecture. Use a new directory outside the
dataset, the host's approved package index, and a unique namespace:

```sh
wheels=$(mktemp -d)
python3 -m pip download --only-binary=:all: --python-version 3.12 --implementation cp \
  --abi cp312 --dest "$wheels" 'harbor-rewardkit==0.2.4'
python3 -B tools/prepare_harbor_images.py --source adapters/harbor/testdata/upstream \
  --namespace "hb-review-$(id -u)-$(date +%s)" --verifier-wheelhouse "$wheels" --apply
```

This option only supports the pinned `secure-python-worker` verifier. It builds
from a temporary Dockerfile with a read-only wheel mount, `pip --no-index` and
`docker build --network=none`. The original Dockerfile and tests remain untouched.
The candidate lock records both the original digest and `verifier_offline_build`
(derived Dockerfile digest and wheel hashes). Keep the wheel directory for replay.
Missing dependencies fail the build without replacing the lock or retrying online.

Live acceptance (`TestHarborContainer`, `HB_TEST_DOCKER=1`) strictly compares
every live Docker image ID against the approved `images.lock.json` and fails on
any drift; it never modifies the input lock.

### RewardKit worker approval

The reviewed `secure-python-worker` fixture runs submissions under a fresh UID.
Its **separate verifier only** needs `CHOWN` for staging, `SETUID` and `SETGID`
for dropping identity, and `DAC_OVERRIDE` for cleaning up worker-owned private
scratch. The verifier still drops all other capabilities, has no mounts or
network, and uses `no-new-privileges`. Tasks cannot request these flags.

For an offline acceptance bundle, run `bash tools/run_harbor_live.sh APPROVED_RESULT_DIR --allow-rewardkit-worker --align-solver-user`.
This checks the approved lock, probes the actual RewardKit 0.2.4 worker's UID,
capabilities and access to private paths, then writes `rewardkit-worker.image`
only inside the run's private adapter copy. The file contains the single approved
verifier image ID and is sealed with the adapter when preparing the pack.
For standalone use or `TestHarborContainer`, provision that file in an isolated
adapter checkout after reviewing the verifier image. Never trust an approval
file supplied by a task. Re-prepare and re-check conformance after any change.
The policy also pins the upstream task and staged test bytes and checks Docker
configuration before start. Other tasks retain the default drop-all policy.

### Solver bind mounts

The live test uses a local, non-remapped daemon and owner-only bind mounts.
For unnamed solvers the matrix sets the invoking non-root UID:GID. For the
`hello-user` solver, `--align-solver-user` preserves the `agent` username.
When the image account differs, the helper stages only `/etc/passwd` and
`/etc/group` in a never-started container, checks its filesystem diff and
commits a uniquely tagged local **solver-only** image. It records the base ID,
solver ID and host identity in `binding.json` for `HB_TEST_HARBOR_BINDING`.
The helper probes executable access and writes before the comparison. The
original images, dataset lock and verifier pins must remain unchanged.
This is an adapted solver run, not evidence of byte-identical solver images.

## Upstream Acceptance Fixtures vs Synthetic Unit Fixture

- `testdata/upstream/`: **4 real upstream Apache-2.0 Harbor tasks** ingested verbatim from
  `https://github.com/harbor-framework/harbor/tree/main/examples/tasks/` (`hello-workdir`,
  `hello-user`, `environment-env-single`, `secure-python-worker`), with provenance in
  [`testdata/upstream/UPSTREAM.md`](testdata/upstream/UPSTREAM.md) and locked digests in
  `testdata/upstream/images.lock.json`.
- `testdata/hello-container/`: **Synthetic non-acceptance** fixture (`acceptance = false`, see
  `SYNTHETIC_NON_ACCEPTANCE.md`) retained strictly for negative capability-refusal unit tests
  and local CLI harness smoke tests.

## Supported vs Explicitly Refused Harbor Capabilities

| Capability | Status | Details / Refusal Code |
|---|---|---|
| Standard Harbor directories (`task.toml`, `instruction.md`, `environment/`, `tests/`, `solution/`, `shared` & `separate` verifier modes) | **Supported** | Prepared into sealed `catalog.json` + untouched `private/<id>/raw_task/` + `image_pin.json` |
| `Dockerfile` & `task.toml` `WORKDIR`, `ENTRYPOINT`, `USER`, static/templated `env`, `artifacts`, CPU/memory/timeout limits | **Supported** | Executed via `docker create/cp/start/inspect/rm` and verified via `docker inspect` |
| Official Harbor reward files (`/logs/verifier/reward.txt`, `/logs/verifier/reward.json`) | **Supported** | Validated in `[0.0, 1.0]`; missing/malformed reward raises verifier error (`infra_ok=false`), never silent `0.0` |
| Live internet (`allow_internet = true`, `allowed_hosts`, `mcp_servers`, explicit `network_mode != "no-network"`) | **Refused** | `HARBOR_REFUSED_INTERNET` |
| Multi-service Compose (`docker-compose.yml`, `services`, `sidecars`, `extra_hosts`, `[[verifier.collect]]`) | **Refused** | `HARBOR_REFUSED_COMPOSE` |
| Privileged containers (`privileged = true`, `docker_socket`, `cap_add`, `devices`, `pid_mode = "host"`) | **Refused** | `HARBOR_REFUSED_PRIVILEGED` |
| Non-replayable state (`[[steps]]`, `replayable = false`, `external_state`, `live_judge`, host `volumes`, symlinks, non-Linux `os`) | **Refused** | `HARBOR_REFUSED_NON_REPLAYABLE` |
| Unpinned tags or mismatched `Dockerfile` / `tests/Dockerfile` without `images.lock.json` | **Refused** | `HARBOR_REFUSED_IMAGE_UNLOCKED` |
