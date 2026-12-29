# Harbor Adapter Test Fixtures (`adapters/harbor/testdata`)

- `upstream/`: **Real upstream Apache-2.0 Harbor tasks** ingested verbatim from `https://github.com/harbor-framework/harbor/tree/main/examples/tasks/` (`hello-workdir`, `hello-user`, `environment-env-single`, `secure-python-worker`), accompanied by `UPSTREAM.md` and `images.lock.json`. Used for `score` vs pinned `harbor==0.24.0` `official` oracle conformance testing.
- `hello-container/`: **Synthetic non-acceptance** fixture (`metadata.synthetic_fixture = true`, `metadata.acceptance = false`) used only for negative capability-refusal unit tests and CLI harness smoke checks.
- `fake_docker.py`: Stateful offline `docker` CLI shim (`image inspect`, `create`, `cp`, `start -a`, `inspect`, `rm -f`) with isolated mount/network namespace container rootfs execution and mid-grading `0700`/`0600` (`mode & 0o077 == 0`) host scratch permission assertions.
