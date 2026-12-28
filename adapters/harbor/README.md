# Harbor External Process Benchmark Adapter (`adapters/harbor`)

`adapters/harbor` is a standalone external process adapter package (`schema = 1`,
`id = "harbor"`, `source = "official"`, `capabilities = ["workspace", "docker", "offline", "replayable"]`)
for running containerized single-container Linux Harbor tasks under Harness Builder's
Universal Benchmark Runtime without modifying `internal/harborimport` (which intentionally
continues to refuse Docker tasks for native file-case conversion).

## Prebuilt Image Lock Requirement (`images.lock.json`)

To preserve deterministic offline execution and read-only `plan` previews, `adapters/harbor`
**never** invokes `docker build` or `docker pull` during `prepare`, `score`, or `official`.
Every containerized Harbor task must resolve to an immutable `sha256:<64hex>` image ID via:

1. An `images.lock.json` file alongside the Harbor task or dataset directory:
   ```json
   {
     "schema": 1,
     "images": {
       "hello-container": {
         "docker_image": "local/harbor-hello-container:1.0",
         "image_id": "sha256:...",
         "platform": "linux/amd64",
         "dockerfile_sha256": "<sha256 of environment/Dockerfile>"
       }
     }
   }
   ```
   When `environment/Dockerfile` is present, `prepare` verifies `dockerfile_sha256` against the
   exact bytes of `environment/Dockerfile` and fails closed on mismatch (`HARBOR_REFUSED_IMAGE_UNLOCKED`).
2. Or, for tasks without a `Dockerfile`, a digest-pinned `docker_image = "repo/img@sha256:<64hex>"` in `task.toml`.

Operators assemble and pre-load images out of band before running `bench check` or trials:

```sh
docker build -t local/harbor-hello-container:1.0 adapters/harbor/testdata/hello-container/environment
docker image inspect --format '{{.Id}}' local/harbor-hello-container:1.0
```

## Supported vs Explicitly Refused Harbor Capabilities

| Capability | Status | Details / Refusal Code |
|---|---|---|
| Standard Harbor directories (`task.toml`, `instruction.md`, `environment/`, `tests/`, `solution/`) | **Supported** | Prepared into sealed `catalog.json` + public/private split trees |
| Container `docker_image`, `workdir`, `user`, static `env`, CPU/memory/timeout limits | **Supported** | Enforced via `docker run --pull=never --network none --workdir ... --user ...` |
| Official Harbor reward files (`/logs/verifier/reward.txt`, `/logs/verifier/reward.json`) | **Supported** | Validated in `[0.0, 1.0]`; missing/malformed reward raises verifier error (`infra_ok=false`), never silent `0.0` |
| Patch submission capture & declared `artifacts` extraction | **Supported** | Preserves file additions, modifications, deletions, and executable bits |
| Live internet (`allow_internet = true`, `allowed_hosts`, `mcp_servers`, `network_mode != "none"`) | **Refused** | `HARBOR_REFUSED_INTERNET` |
| Multi-service Compose (`docker-compose.yml`, `services`, `sidecars`, `extra_hosts`) | **Refused** | `HARBOR_REFUSED_COMPOSE` |
| Privileged containers (`privileged = true`, `docker_socket`, `cap_add`, `devices`, `pid_mode = "host"`) | **Refused** | `HARBOR_REFUSED_PRIVILEGED` |
| Non-replayable state (`[[steps]]`, `replayable = false`, `external_state`, `live_judge`, host `volumes`, symlinks, non-Linux `os`) | **Refused** | `HARBOR_REFUSED_NON_REPLAYABLE` |
| Unpinned tags or mismatched `Dockerfile` without `images.lock.json` | **Refused** | `HARBOR_REFUSED_IMAGE_UNLOCKED` |

## Offline Unit Tests (Zero Docker Daemon Required)

```sh
python3 -B -m unittest discover -s adapters/harbor -p 'test_*.py'
```
