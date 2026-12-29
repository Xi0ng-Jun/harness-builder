# Upstream Harbor Tasks Attribution & Provenance

- **Upstream Repository**: https://github.com/harbor-framework/harbor
- **Upstream Path**: `examples/tasks/`
- **Upstream Commit**: `205ace3051ae2dc1dbffde222b944896093b576f` (`2026-12-29T02:03:00Z`; tasks `hello-workdir`, `hello-user`, and `environment-env-single` match `v0.24.0` tag `b53b8134e1241686dca7759af188f987ecc48e8b`)
- **License**: Apache License 2.0 (`Apache-2.0`, https://github.com/harbor-framework/harbor/blob/main/LICENSE)

All files inside each task directory (`hello-workdir/`, `hello-user/`, `environment-env-single/`, `secure-python-worker/`) are ingested verbatim without modification.

## Source URLs

- `hello-workdir`: https://github.com/harbor-framework/harbor/tree/205ace3051ae2dc1dbffde222b944896093b576f/examples/tasks/hello-workdir
- `hello-user`: https://github.com/harbor-framework/harbor/tree/205ace3051ae2dc1dbffde222b944896093b576f/examples/tasks/hello-user
- `environment-env-single`: https://github.com/harbor-framework/harbor/tree/205ace3051ae2dc1dbffde222b944896093b576f/examples/tasks/environment-env-single
- `secure-python-worker`: https://github.com/harbor-framework/harbor/tree/205ace3051ae2dc1dbffde222b944896093b576f/examples/tasks/secure-python-worker

## Verbatim File Checksums (SHA-256)

| Relative Path | Mode | Bytes | SHA-256 |
|---|---:|---:|---|
| `environment-env-single/environment/Dockerfile` | `100644` | 193 | `da848742cf1e9225a223def27d46817135628bd2e81b0a6801d457b846d8d2e1` |
| `environment-env-single/environment/entrypoint.sh` | `100755` | 152 | `38296cc29ab4abac6b971ceae3717bb1e9b7b3f644ff1230bfa8b04abdbf4421` |
| `environment-env-single/instruction.md` | `100644` | 83 | `955988f48e95c224ad9186d020001a5186f495d32080aa0fbbc1d7b45b210f50` |
| `environment-env-single/task.toml` | `100644` | 548 | `1dc303f6554fc6029df7e4b5f75cdba8c6f62bb00545d5b8950b6793f6723516` |
| `environment-env-single/tests/test.sh` | `100755` | 352 | `14e61b14f647f217a90e2b642c59da8213ee9493489bdb4d97005344b9c93f4d` |
| `hello-user/environment/Dockerfile` | `100644` | 220 | `6a654ee4be47acfa3a63d6041f4be72466dadd7d99bee31aee5a53ddcbccfb6a` |
| `hello-user/instruction.md` | `100644` | 136 | `d47e8cb70e7c4aa0a6a1e0ef5c6a4c0c551d4cc3e1e1b754270e3fb81e511f20` |
| `hello-user/solution/solve.sh` | `100755` | 320 | `48bde1aaedac945b7c4add44445aec9d9fc9c3d31bd19928ed5f81ed4ad55bc7` |
| `hello-user/task.toml` | `100644` | 494 | `51347351a9754c18033e4136b5afef945c17a0c256506eac6c50cbf6596d4e76` |
| `hello-user/tests/test.sh` | `100755` | 305 | `66b8d158ce5c697dc61cc3b6c34433490e8e3f85de30dd6b9e4617e1615e7588` |
| `hello-workdir/environment/Dockerfile` | `100644` | 123 | `816135c3f5676d7819bf57583727752bc98a547e58071b1a32ee4e236606a383` |
| `hello-workdir/instruction.md` | `100644` | 88 | `74e3bd38e039ece74bdceec3d7d9727fcbe8556d8ceb3d1087c2590e5128ba95` |
| `hello-workdir/solution/solve.sh` | `100755` | 30 | `64624b090a2a1342d5857bd029eaab71547398bf95db837e64e77ad61cc5509c` |
| `hello-workdir/task.toml` | `100644` | 581 | `a3a813977dd0d15d4a39073444f01bc5d883fcf06d757133027defe1378c3e6c` |
| `hello-workdir/tests/test.sh` | `100755` | 345 | `0f98ebb592c36e8e4a427c051cdc2823538cdbe96632ac122794d6b748c35834` |
| `secure-python-worker/README.md` | `100644` | 2065 | `5806bc7c3199fc65846dcf08bd09dd0aad62b0460112742aaaf5524835c8af0c` |
| `secure-python-worker/environment/Dockerfile` | `100644` | 69 | `db71eb460b2d66222a11882efbb88012ebc6d1b6d5f55c8eeac31aad0ccc8058` |
| `secure-python-worker/environment/solution.py` | `100644` | 156 | `22e33992bec65f296fc6b084c6c7ef82cc8497cb5820e5e4149ff34231940b2f` |
| `secure-python-worker/instruction.md` | `100644` | 618 | `e889b7f449a556156d9e54aec2ab4b3cbaa9b2cf06fe7a370bc4eaa3a7f2dcec` |
| `secure-python-worker/solution/solve.sh` | `100644` | 137 | `a51ba4de74da23a842a15a45aadbf9bc07e5aa2dda051c3c3a5dd1322853fea3` |
| `secure-python-worker/task.toml` | `100644` | 527 | `e4edd71492b0ff6dba051ed4d278112c9114f00abb9fae65efbfddc332eaee13` |
| `secure-python-worker/tests/Dockerfile` | `100644` | 166 | `ebb0e01607d82b2de1fab059f6603e1b1c09786b2093ae8e7d362681ab9a0413` |
| `secure-python-worker/tests/check.py` | `100644` | 1352 | `1a79e9e57d54601d805f48d1c71364a9321b7105ab7798d36bab5538116050db` |
| `secure-python-worker/tests/test.sh` | `100644` | 75 | `961852141e572e3ee27b71bb40a052ff7b510e18b1de8d6e3bce57dcf43f8337` |
