"""Bootstrap CVDP v1.2.2 checkout, v1.1.0 datasets, materialized tasks, and offline Docker images."""
from __future__ import annotations

import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import ssl
import subprocess
import tarfile
import tempfile
import tomllib
import urllib.request

from . import (
    CLAUDE_CODE_NPM, CLAUDE_IMAGE, CVDP_BENCH_COMMIT, CVDP_BENCH_REPO,
    CVDP_BENCH_TAG, CVDP_HF_BASE, DSH_IMAGE, DSH_NPM, DSH_SRI,
    DUAL_PORT_MEMORY_REF_SV, SIM_IMAGE, TASKSETS,
)

PERM_FIX_SH = (
    "find /opt /venv /usr/local \\( -type d ! -perm -055 "
    "-o -type f ! -perm -044 -o -type f -perm /111 ! -perm -011 \\) "
    "-exec chmod a+rX {} + 2>/dev/null || true"
)
PLAN_SCHEMA_VERSION = 2


def _sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for blk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(blk)
    return h.hexdigest()


_CRED_URL_RE = re.compile(r"(https?://)[^/@\s]+@")


def _scrub_cmd(argv: list[str]) -> list[str]:
    return [_CRED_URL_RE.sub(r"\1<REDACTED>@", str(a)) for a in argv]


def _run_checked(argv: list[str], **kwargs) -> subprocess.CompletedProcess:
    try:
        return subprocess.run(argv, check=True, **kwargs)
    except subprocess.CalledProcessError as exc:
        raise RuntimeError(f"Command failed (rc={exc.returncode}): {_scrub_cmd(list(exc.cmd))}") from None


def _collect_host_ca_pem() -> bytes:
    chunks: list[bytes] = []
    seen_Real: set[Path] = set()
    env_files = [
        os.environ.get("SSL_CERT_FILE"),
        os.environ.get("REQUESTS_CA_BUNDLE"),
        os.environ.get("CURL_CA_BUNDLE"),
    ]
    sys_bundles = [
        "/etc/ssl/certs/ca-certificates.crt",
        "/etc/pki/tls/certs/ca-bundle.crt",
        "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
        "/etc/ssl/ca-bundle.pem",
        "/etc/ssl/cert.pem",
    ]
    for raw in [*env_files, *sys_bundles]:
        if not raw:
            continue
        p = Path(raw)
        try:
            rp = p.resolve(strict=True)
            if rp.is_file() and rp not in seen_Real:
                data = rp.read_bytes()
                if b"BEGIN CERTIFICATE" in data:
                    chunks.append(data)
                    seen_Real.add(rp)
                    if raw in sys_bundles:
                        break
        except OSError:
            continue
    for anchor_dir in ("/usr/local/share/ca-certificates", "/etc/pki/ca-trust/source/anchors"):
        ad = Path(anchor_dir)
        if ad.is_dir():
            for p in sorted(ad.rglob("*")):
                try:
                    rp = p.resolve(strict=True)
                    if rp.is_file() and rp not in seen_Real:
                        data = rp.read_bytes()
                        if b"BEGIN CERTIFICATE" in data:
                            chunks.append(data)
                            seen_Real.add(rp)
                except OSError:
                    continue
    return b"\n".join(chunks) + (b"\n" if chunks else b"")


def _download(url: str, dest: Path, expected_sha256: str | None = None) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    if dest.is_file():
        if expected_sha256 is None or _sha256(dest) == expected_sha256:
            return
        dest.unlink()
    tmp = dest.with_suffix(dest.suffix + ".part")
    curl_bin = shutil.which("curl")
    if curl_bin:
        _run_checked([
            curl_bin, "--retry", "6", "--retry-delay", "2", "--retry-all-errors",
            "--http1.1", "-fSL", "-A", "hb-cvdp-bootstrap/1.0", "-o", str(tmp), url,
        ])
    else:
        req = urllib.request.Request(url, headers={"User-Agent": "hb-cvdp-bootstrap/1.0"})
        ca_pem = _collect_host_ca_pem()
        ctx = ssl.create_default_context()
        if ca_pem:
            ctx.load_verify_locations(cadata=ca_pem.decode("ascii", errors="ignore"))
        with urllib.request.urlopen(req, timeout=180, context=ctx) as resp, tmp.open("wb") as out:
            shutil.copyfileobj(resp, out)
    if expected_sha256 is not None:
        got = _sha256(tmp)
        if got != expected_sha256:
            tmp.unlink(missing_ok=True)
            raise RuntimeError(f"SHA-256 mismatch for {url}: got {got}, expected {expected_sha256}")
    tmp.replace(dest)


def _parse_dotenv(text: str) -> dict[str, str]:
    env: dict[str, str] = {}
    for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("export "):
            line = line[7:].strip()
        if "=" not in line:
            continue
        k, v = line.split("=", 1)
        k, v = k.strip(), v.strip()
        if len(v) >= 2 and ((v[0] == v[-1] == '"') or (v[0] == v[-1] == "'")):
            v = v[1:-1]
        env[k] = v
    return env


def _load_yaml_services(compose_text: str, sim_image: str | None = None) -> dict:
    try:
        import yaml
        return yaml.safe_load(compose_text)
    except ImportError:
        if not sim_image:
            raise RuntimeError("PyYAML is required on host when --skip-images is used")
        out = subprocess.check_output(
            ["docker", "run", "--rm", "--network", "none", "-i", "--entrypoint",
             "/venv/bin/python", sim_image, "-c",
             "import sys, yaml, json; print(json.dumps(yaml.safe_load(sys.stdin.read())))"],
            input=compose_text, text=True, timeout=60,
        )
        return json.loads(out)


def build_service_plans(
    tid: str,
    harness: dict,
    *,
    heavy: bool,
    sim_image: str | None = None,
) -> list[dict]:
    """Compile verifier service plans matching official CVDP v1.2.2 Repository / AgenticRepository."""
    dc = _load_yaml_services(harness["docker-compose.yml"], sim_image=sim_image)
    wdir = "/rundir" if heavy else "/code/rundir"
    services: list[dict] = []
    # Preserve YAML declaration order (official repository.py:1221 iterates data["services"].keys()).
    for sname, scfg in (dc.get("services") or {}).items():
        scfg = scfg or {}
        env_map: dict[str, str] = {}
        ef_list = scfg.get("env_file") or []
        if isinstance(ef_list, str):
            ef_list = [ef_list]
        for ef in ef_list:
            ef_rel = ef.removeprefix("./")
            if ef_rel in harness and harness[ef_rel] is not None:
                env_map.update(_parse_dotenv(harness[ef_rel]))
        inline_env = scfg.get("environment") or {}
        if isinstance(inline_env, list):
            for item in inline_env:
                if "=" in str(item):
                    k, v = str(item).split("=", 1)
                    env_map[k] = v
        elif isinstance(inline_env, dict):
            for k, v in inline_env.items():
                env_map[str(k)] = str(v)
        cmd = scfg.get("command")
        argv = shlex.split(cmd) if isinstance(cmd, str) else [str(x) for x in (cmd or [])]
        if not argv:
            raise RuntimeError(f"{tid}/{sname}: empty verifier command")
        services.append({"name": sname, "argv": argv, "environment": env_map, "workdir": wdir})
    if not services:
        raise RuntimeError(f"{tid}: no services found in docker-compose.yml")
    return services


def validate_service_plans(tid: str, services: list[dict], *, heavy: bool) -> list[dict]:
    expected_wdir = "/rundir" if heavy else "/code/rundir"
    if not isinstance(services, list) or not services:
        raise RuntimeError(f"{tid}: invalid or empty service plan list")
    for svc in services:
        if svc.get("workdir") != expected_wdir:
            raise RuntimeError(
                f"{tid}/{svc.get('name')}: contradictory workdir {svc.get('workdir')!r}, expected {expected_wdir!r}"
            )
        if not svc.get("name") or not svc.get("argv"):
            raise RuntimeError(f"{tid}: malformed service entry {svc!r}")
    return services


def compile_all_verifier_plans(
    repo_root: Path,
    out_path: Path | None = None,
    *,
    sim_image: str | None = None,
) -> dict[str, list[dict]]:
    """Non-destructively compile canonical v2 verifier plans for all 167 tasks from bundled assets."""
    assets_dir = Path(__file__).resolve().parent / "assets"
    all_plans: dict[str, list[dict]] = {}
    for taskset_name, spec in TASKSETS.items():
        manifest = tomllib.loads(
            (repo_root / "src/harness_builder/tasksets" / f"{taskset_name}.toml").read_text("utf-8")
        )
        wanted_ids = set(manifest["sets"]["practice"]) | set(manifest["sets"]["exam"])
        gz_asset = assets_dir / (spec["jsonl"] + ".gz")
        raw_bytes = gzip.decompress(gz_asset.read_bytes())
        got_sha = hashlib.sha256(raw_bytes).hexdigest()
        if got_sha != spec["sha256"]:
            raise RuntimeError(f"{gz_asset}: SHA-256 mismatch ({got_sha} != {spec['sha256']})")
        for line in raw_bytes.decode("utf-8").splitlines():
            if not line.strip():
                continue
            row = json.loads(line)
            tid = row["id"]
            if tid in wanted_ids:
                all_plans[tid] = build_service_plans(
                    tid, row.get("harness") or {}, heavy=bool(spec["heavy"]), sim_image=sim_image,
                )
    if out_path is not None:
        out_path.parent.mkdir(parents=True, exist_ok=True)
        payload = (json.dumps(dict(sorted(all_plans.items())), indent=2) + "\n").encode("utf-8")
        if out_path.suffix == ".gz":
            buf = io.BytesIO()
            with gzip.GzipFile(filename="verifier_plans.json", mode="wb", fileobj=buf, mtime=0) as gz:
                gz.write(payload)
            out_path.write_bytes(buf.getvalue())
        else:
            out_path.write_bytes(payload)
    return dict(sorted(all_plans.items()))


def _copy_repo_tree(
    src_dir: Path,
    dst_dir: Path,
    boundary_real: Path,
    _ancestors: frozenset[Path] = frozenset(),
) -> None:
    """Copy a git checkout into a pure regular-file tree, skipping dangling/escaping/cyclic symlinks."""
    dst_dir.mkdir(parents=True, exist_ok=True)
    cur_real = src_dir.resolve()
    seen_dirs = _ancestors | {cur_real}
    for entry in sorted(os.scandir(src_dir), key=lambda e: e.name):
        name = entry.name
        if name in (".git", "__pycache__") or name.endswith((".pyc", ".pyo")):
            continue
        p = Path(entry.path)
        dst_p = dst_dir / name
        if entry.is_symlink():
            try:
                target_real = p.resolve(strict=True)
            except (OSError, RuntimeError):
                # Dangling or broken symlink loop (e.g. unpopulated submodule link in cva6)
                continue
            if not target_real.is_relative_to(boundary_real):
                continue
            if target_real.is_dir():
                if target_real in seen_dirs:
                    continue
                _copy_repo_tree(target_real, dst_p, boundary_real, seen_dirs)
            elif target_real.is_file():
                shutil.copy2(target_real, dst_p)
        elif entry.is_dir(follow_symlinks=False):
            _copy_repo_tree(p, dst_p, boundary_real, seen_dirs)
        elif entry.is_file(follow_symlinks=False):
            shutil.copy2(p, dst_p)


def _materialize_heavy_bundle(bundle: Path, commit: str, dst_code: Path) -> None:
    if not re.fullmatch(r"[0-9a-fA-F]{40}", commit):
        raise ValueError(f"Invalid heavy commit: {commit!r}")
    with tempfile.TemporaryDirectory(prefix="hb-cvdp-bundle-") as tmp:
        root = Path(tmp)
        chk = root / "checkout"
        chk.mkdir()
        env = {"PATH": os.defpath, "HOME": str(root), "LC_ALL": "C",
               "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
               "GIT_TERMINAL_PROMPT": "0"}
        subprocess.run(["git", "-C", str(chk), "init", "-q"], env=env, check=True)
        subprocess.run(["git", "-C", str(chk), "fetch", "-q",
                        "--no-tags", str(bundle), commit], env=env, check=True)
        subprocess.run(["git", "-C", str(chk), "checkout", "-q", "--detach",
                        "--force", commit], env=env, check=True)
        chk_real = chk.resolve(strict=True)
        is_wrapper = ("cvdp_" in bundle.name or "cvdp-" in bundle.name) and "_ext_" not in bundle.name
        if is_wrapper:
            ext = chk / "external"
            if not ext.is_dir() or ext.is_symlink():
                raise RuntimeError(f"Expected external/ directory in {bundle.name}@{commit}")
            _copy_repo_tree(ext, dst_code, chk_real)
            if (chk / "docs").is_dir() and not (chk / "docs").is_symlink():
                _copy_repo_tree(chk / "docs", dst_code / "docs", chk_real)
        else:
            _copy_repo_tree(chk, dst_code, chk_real)


def materialize_taskset(
    cvdp_data_root: Path,
    repo_root: Path,
    taskset_name: str,
    *,
    sim_image: str | None = SIM_IMAGE,
) -> Path:
    spec = TASKSETS[taskset_name]
    manifest = tomllib.loads(
        (repo_root / "src/harness_builder/tasksets" / f"{taskset_name}.toml").read_text("utf-8")
    )
    wanted_ids = set(manifest["sets"]["practice"]) | set(manifest["sets"]["exam"])
    jsonl_path = cvdp_data_root / "dataset" / spec["jsonl"]
    assets_dir = Path(__file__).resolve().parent / "assets"
    gz_asset = assets_dir / (spec["jsonl"] + ".gz")
    vendor_jsonl = repo_root / "vendor/dataset" / spec["jsonl"]
    if not jsonl_path.is_file() or _sha256(jsonl_path) != spec["sha256"]:
        jsonl_path.parent.mkdir(parents=True, exist_ok=True)
        if gz_asset.is_file():
            with gzip.open(gz_asset, "rb") as gz_in, jsonl_path.open("wb") as out_f:
                shutil.copyfileobj(gz_in, out_f)
        elif vendor_jsonl.is_file():
            shutil.copy2(vendor_jsonl, jsonl_path)
    _download(f"{CVDP_HF_BASE}/{spec['jsonl']}", jsonl_path, spec["sha256"])

    rows = {}
    for line in jsonl_path.read_text("utf-8").splitlines():
        if line.strip():
            r = json.loads(line)
            if r["id"] in wanted_ids:
                rows[r["id"]] = r
    if set(rows) != wanted_ids:
        raise RuntimeError(f"Dataset {jsonl_path} missing IDs: {sorted(wanted_ids - set(rows))}")

    bundles_dir = cvdp_data_root / "dataset" / "bundles"
    if spec["heavy"]:
        needed_repos = sorted({r["context"]["repo"] for r in rows.values()})
        for repo_ref in needed_repos:
            bname = f"{repo_ref}.bundle" if not repo_ref.endswith(".bundle") else repo_ref
            url = f"{CVDP_HF_BASE}/cvdp_v1.1.0_agentic_heavy_code_generation_public/{bname}"
            _download(url, bundles_dir / bname)

    out_root = cvdp_data_root / "tasks" / taskset_name
    marker = out_root / ".materialized.json"
    if marker.is_file():
        meta = json.loads(marker.read_text("utf-8"))
        if (
            meta.get("sha256") == spec["sha256"]
            and meta.get("count") == len(wanted_ids)
            and meta.get("plan_schema") == PLAN_SCHEMA_VERSION
        ):
            return out_root

    if out_root.exists():
        shutil.rmtree(out_root)
    out_root.mkdir(parents=True, exist_ok=True)

    precompiled_plans: dict[str, list[dict]] = {}
    plans_gz = assets_dir / "verifier_plans.json.gz"
    if plans_gz.is_file():
        with gzip.open(plans_gz, "rt", encoding="utf-8") as pf:
            precompiled_plans = json.load(pf)

    for tid in sorted(rows):
        row = rows[tid]
        tdir = out_root / tid
        pub_code = tdir / "public" / "code"
        ver_dir = tdir / "verifier"
        (ver_dir / "src").mkdir(parents=True, exist_ok=True)
        (ver_dir / "rundir").mkdir(parents=True, exist_ok=True)

        if spec["heavy"]:
            repo_ref = row["context"]["repo"]
            bname = f"{repo_ref}.bundle" if not repo_ref.endswith(".bundle") else repo_ref
            _materialize_heavy_bundle(bundles_dir / bname, row["context"]["commit"], pub_code)
            (pub_code / "rundir").mkdir(parents=True, exist_ok=True)
        else:
            for std in ("docs", "rtl", "verif", "rundir"):
                (pub_code / std).mkdir(parents=True, exist_ok=True)
            for rel, content in (row.get("context") or {}).items():
                if content is None:
                    continue
                target = (pub_code / rel).resolve()
                if not target.is_relative_to(pub_code.resolve()):
                    raise RuntimeError(f"{tid}: unsafe context path {rel!r}")
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text(content, encoding="utf-8")

        prompt = (row.get("prompt") or "").strip()
        hint = (
            "\n\n## Workspace Environment\n"
            "- Current working directory: `/code`\n"
            "- Available offline EDA tools: `iverilog`, `vvp`, `verilator`, `yosys`, `pytest`, `cocotb` (`/venv/bin/python`).\n"
            "- Save all modified or newly created design files directly inside `/code`.\n"
        )
        (tdir / "public" / "instruction.md").write_text(prompt + hint, encoding="utf-8")
        (tdir / "public" / "prompt.json").write_text(
            json.dumps({"id": tid, "prompt": prompt}, indent=2) + "\n", encoding="utf-8"
        )

        harness = row.get("harness") or {}
        for rel, content in harness.items():
            if content is None or rel in ("Dockerfile", "docker-compose.yml"):
                continue
            cleaned = content.replace("__OSS_SIM_IMAGE__", SIM_IMAGE).replace("__OSS_PNR_IMAGE__", SIM_IMAGE)
            target = (ver_dir / rel).resolve()
            if not target.is_relative_to(ver_dir.resolve()):
                raise RuntimeError(f"{tid}: unsafe harness path {rel!r}")
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(cleaned, encoding="utf-8")
        if (ver_dir / "harness_library.py").is_file() and not (ver_dir / "src/harness_library.py").exists():
            shutil.copy2(ver_dir / "harness_library.py", ver_dir / "src/harness_library.py")

        if tid in precompiled_plans:
            services = validate_service_plans(tid, precompiled_plans[tid], heavy=bool(spec["heavy"]))
        else:
            services = build_service_plans(tid, harness, heavy=bool(spec["heavy"]), sim_image=sim_image)
        (ver_dir / "plan.json").write_text(
            json.dumps(
                {"task_id": tid, "heavy": spec["heavy"], "plan_schema": PLAN_SCHEMA_VERSION, "services": services},
                indent=2,
            ) + "\n",
            encoding="utf-8",
        )

    _prepare_reference_fixtures(cvdp_data_root, taskset_name, out_root, bundles_dir)
    marker.write_text(
        json.dumps(
            {"sha256": spec["sha256"], "count": len(wanted_ids), "plan_schema": PLAN_SCHEMA_VERSION},
            indent=2,
        ) + "\n",
        encoding="utf-8",
    )
    return out_root


def _prepare_reference_fixtures(
    cvdp_data_root: Path, taskset_name: str, tasks_root: Path, bundles_dir: Path
) -> None:
    spec = TASKSETS[taskset_name]
    ref_tid = spec["ref_task"]
    pub_src = tasks_root / ref_tid / "public" / "code"
    ref_root = cvdp_data_root / "references" / taskset_name
    if ref_root.exists():
        shutil.rmtree(ref_root)
    ref_code = ref_root / "ref" / "submission" / "code"
    wrong_code = ref_root / "wrong" / "submission" / "code"
    shutil.copytree(pub_src, ref_code, symlinks=False)
    shutil.copytree(pub_src, wrong_code, symlinks=False)

    target_file = ref_code / spec["ref_relpath"]
    target_file.parent.mkdir(parents=True, exist_ok=True)
    if taskset_name == "cvdp-agentic-oss":
        target_file.write_text(DUAL_PORT_MEMORY_REF_SV, encoding="utf-8")
    elif taskset_name == "cvdp-heavy-oss":
        bundle = bundles_dir / "cvdp_agentic_heavy_802.11a.bundle"
        clean_commit = "e9a732281d47bda1b4a346ef2aca6f97a1717f82"
        with tempfile.TemporaryDirectory(prefix="hb-cvdp-ref-") as tmp:
            subprocess.run(["git", "-C", tmp, "init", "-q"], check=True)
            subprocess.run(["git", "-C", tmp, "fetch", "-q", str(bundle), clean_commit], check=True)
            clean_v = subprocess.check_output(
                ["git", "-C", tmp, "show", f"{clean_commit}:external/Hardware/Transmitter/Transmitter.v"],
                text=True,
            )
            target_file.write_text(clean_v, encoding="utf-8")


def ensure_hb_host_binary(repo_root: Path, target_bin: Path, *, force: bool = False) -> Path:
    if not force and target_bin.is_file() and os.access(target_bin, os.X_OK):
        return target_bin
    target_bin.parent.mkdir(parents=True, exist_ok=True)
    version = tomllib.loads((repo_root / "pyproject.toml").read_text("utf-8"))["project"]["version"]
    ldflags = f"-s -w -X main.version={version}"
    vendor_tar = Path(__file__).resolve().parent / "assets/go-vendor.tar.gz"
    go_cands = [
        shutil.which("go"),
        str(Path.home() / ".cache/hb-go-toolchain/go/bin/go"),
        "/usr/local/go/bin/go",
    ]
    go_bin = next((g for g in go_cands if g and Path(g).is_file() and os.access(g, os.X_OK)), None)

    tmp_bin = target_bin.parent / f".{target_bin.name}.new.{os.getpid()}"
    try:
        with tempfile.TemporaryDirectory(prefix="hb-go-src-") as tmp_src:
            src_copy = Path(tmp_src) / "repo"
            shutil.copytree(
                repo_root, src_copy, symlinks=False,
                ignore=shutil.ignore_patterns(".git", "dist-release", "website", "__pycache__", "*.pyc"),
            )
            mod_flags = []
            if vendor_tar.is_file():
                with tarfile.open(vendor_tar, "r:gz") as tf:
                    tf.extractall(src_copy, filter="data")
                mod_flags = ["-mod=vendor"]

            if go_bin:
                print(f"  [build] Building static hb-host offline with host Go ({go_bin}) -> {target_bin} ...")
                env = dict(os.environ, GOOS="linux", GOARCH="amd64", GOAMD64="v1", CGO_ENABLED="0", GOPROXY="off")
                _run_checked(
                    [go_bin, "build", *mod_flags, "-buildvcs=false", "-trimpath", "-ldflags", ldflags, "-o", str(tmp_bin), "."],
                    cwd=str(src_copy), env=env,
                )
            else:
                print(f"  [build] Host Go not found; building static hb-host offline via golang:1.24 Docker container -> {target_bin} ...")
                uid_gid = f"{os.getuid()}:{os.getgid()}"
                net_mode = "none" if mod_flags else "host"
                argv = [
                    "docker", "run", "--rm", "--network", net_mode, "--user", uid_gid,
                    "--mount", f"type=bind,src={src_copy.resolve()},dst=/src,readonly",
                    "--mount", f"type=bind,src={target_bin.parent.resolve()},dst=/out",
                    "-w", "/src",
                    "-e", "HOME=/tmp", "-e", "GOCACHE=/tmp/go-build", "-e", "GOPATH=/tmp/go",
                    "-e", "GOOS=linux", "-e", "GOARCH=amd64", "-e", "GOAMD64=v1", "-e", "CGO_ENABLED=0",
                    "-e", "GOPROXY=off" if mod_flags else f"GOPROXY={os.environ.get('GOPROXY', 'https://proxy.golang.org,direct')}",
                    "golang:1.24", "go", "build", *mod_flags, "-buildvcs=false", "-trimpath",
                    "-ldflags", ldflags, "-o", f"/out/{tmp_bin.name}", ".",
                ]
                _run_checked(argv)
        tmp_bin.chmod(0o755)
        tmp_bin.replace(target_bin)
        return target_bin
    finally:
        tmp_bin.unlink(missing_ok=True)


def _docker_build_cmd(dockerfile: Path, tag: str, context_dir: Path) -> list[str]:
    cmd = ["docker", "build", "--network", "host", "-f", str(dockerfile), "-t", tag]
    for k in ("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
              "http_proxy", "https_proxy", "no_proxy", "all_proxy"):
        v = os.environ.get(k)
        if v:
            cmd += ["--build-arg", f"{k}={v}"]
    cmd.append(str(context_dir))
    return cmd


def _auto_detect_dsh_donor() -> str | None:
    if _docker_has_image("hb-alw-dsh:check-437bcb2acf7d44eaa8a48f902768c2cc"):
        return "hb-alw-dsh:check-437bcb2acf7d44eaa8a48f902768c2cc"
    try:
        imgs = subprocess.check_output(
            ["docker", "images", "--format", "{{.Repository}}:{{.Tag}}"], text=True, timeout=15
        ).splitlines()
        for img in imgs:
            if img.startswith("hb-alw-dsh:") and "<none>" not in img:
                return img
    except (OSError, subprocess.SubprocessError):
        pass
    return None


def _docker_has_image(tag: str) -> bool:
    return subprocess.run(
        ["docker", "image", "inspect", "--format", "{{.Id}}", tag],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    ).returncode == 0


def ensure_cvdp_images(
    cvdp_data_root: Path,
    repo_root: Path,
    *,
    claude_donor: str | None = None,
    dsh_donor: str | None = None,
    dsh_v0_src: Path | None = None,
) -> dict[str, str]:
    assets_dir = Path(__file__).resolve().parent / "assets"
    vendor_docker = repo_root / "vendor/cvdp_benchmark/docker"
    if (assets_dir / "Dockerfile.sim").is_file() and (assets_dir / "requirements.txt").is_file():
        sim_df_src = assets_dir / "Dockerfile.sim"
        sim_req_src = assets_dir / "requirements.txt"
    elif (vendor_docker / "Dockerfile.sim").is_file() and (vendor_docker / "requirements.txt").is_file():
        sim_df_src = vendor_docker / "Dockerfile.sim"
        sim_req_src = vendor_docker / "requirements.txt"
    else:
        bench_dir = cvdp_data_root / "cvdp_benchmark"
        if not (bench_dir / ".git").is_dir():
            _run_checked(
                ["git", "clone", "--depth", "1", "--branch", CVDP_BENCH_TAG, CVDP_BENCH_REPO, str(bench_dir)]
            )
        head = subprocess.check_output(["git", "-C", str(bench_dir), "rev-parse", "HEAD"], text=True).strip()
        if head != CVDP_BENCH_COMMIT:
            raise RuntimeError(f"CVDP repo HEAD mismatch: got {head}, expected {CVDP_BENCH_COMMIT}")
        sim_df_src = bench_dir / "docker/Dockerfile.sim"
        sim_req_src = bench_dir / "docker/requirements.txt"

    host_ca_pem = _collect_host_ca_pem()
    ca_dockerfile_snippet = (
        "\nCOPY host-ca.crt /tmp/host-ca.crt\n"
        "RUN if [ -s /tmp/host-ca.crt ]; then cat /tmp/host-ca.crt >> /etc/ssl/certs/ca-certificates.crt; fi && "
        "rm -f /tmp/host-ca.crt\n"
        "ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt \\\n"
        "    GIT_SSL_CAINFO=/etc/ssl/certs/ca-certificates.crt \\\n"
        "    CURL_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt \\\n"
        "    REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt \\\n"
        "    NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt \\\n"
        "    NPM_CONFIG_CAFILE=/etc/ssl/certs/ca-certificates.crt \\\n"
        "    UV_NATIVE_TLS=true\n\n"
    )

    if not _docker_has_image(SIM_IMAGE):
        print(f"  [build] Building {SIM_IMAGE} from CVDP v1.2.2 docker/Dockerfile.sim (injecting host CA bundle={bool(host_ca_pem.strip())}) ...")
        with tempfile.TemporaryDirectory(prefix="hb-cvdp-sim-") as ctx:
            ctx_p = Path(ctx)
            (ctx_p / "docker").mkdir()
            shutil.copy2(sim_req_src, ctx_p / "docker/requirements.txt")
            (ctx_p / "host-ca.crt").write_bytes(host_ca_pem)
            raw_df = sim_df_src.read_text("utf-8")
            marker = "RUN git clone"
            if marker not in raw_df:
                raise RuntimeError("Unexpected Dockerfile.sim layout: missing 'RUN git clone'")
            patched_df = raw_df.replace(marker, ca_dockerfile_snippet + marker, 1)
            (ctx_p / "Dockerfile.sim").write_text(patched_df, encoding="utf-8")
            _run_checked(_docker_build_cmd(ctx_p / "Dockerfile.sim", SIM_IMAGE, ctx_p))

    if not _docker_has_image(CLAUDE_IMAGE):
        donor = claude_donor if (claude_donor and _docker_has_image(claude_donor)) else (
            "ssap-alw-agent:2.1.302" if _docker_has_image("ssap-alw-agent:2.1.302") else None
        )
        print(f"  [build] Building {CLAUDE_IMAGE} (donor={donor or 'npm'}) ...")
        with tempfile.TemporaryDirectory(prefix="hb-cvdp-cc-") as ctx:
            ctx_p = Path(ctx)
            (ctx_p / "host-ca.crt").write_bytes(host_ca_pem)
            df = ctx_p / "Dockerfile"
            if donor:
                df.write_text(
                    f"FROM {donor} AS donor\n"
                    "RUN mkdir -p /tmp/donor-cc && cp -a /opt/claude-code /tmp/donor-cc/claude-code && "
                    "if [ ! -x /tmp/donor-cc/claude-code/bin/node ] && command -v node >/dev/null 2>&1; then "
                    "mkdir -p /tmp/donor-cc/claude-code/bin && "
                    "cp -L \"$(command -v node)\" /tmp/donor-cc/claude-code/bin/node && "
                    "chmod 0755 /tmp/donor-cc/claude-code/bin/node; fi\n"
                    f"FROM {SIM_IMAGE}\n"
                    "COPY --from=donor /tmp/donor-cc/claude-code /opt/claude-code\n"
                    "RUN if [ -x /opt/claude-code/bin/node ] && [ ! -e /usr/local/bin/node ]; then "
                    "ln -s /opt/claude-code/bin/node /usr/local/bin/node; fi && "
                    "if ! /opt/claude-code/bin/claude --version >/dev/null 2>&1; then "
                    "rm -f /opt/claude-code/bin/node /usr/local/bin/node && "
                    "curl --retry 6 --retry-delay 2 --retry-all-errors --http1.1 -fsSL https://deb.nodesource.com/setup_24.x | bash - && "
                    "apt-get install -y --no-install-recommends nodejs && rm -rf /var/lib/apt/lists/*; fi && "
                    f"{PERM_FIX_SH} && /opt/claude-code/bin/claude --version\n",
                    encoding="utf-8",
                )
            else:
                df.write_text(
                    f"FROM {SIM_IMAGE}\n"
                    "RUN curl --retry 6 --retry-delay 2 --retry-all-errors --http1.1 -fsSL https://deb.nodesource.com/setup_24.x | bash - && "
                    "apt-get install -y --no-install-recommends nodejs && rm -rf /var/lib/apt/lists/*\n"
                    f"RUN npm install --global --no-audit --no-fund --prefix /opt/claude-code {CLAUDE_CODE_NPM} && "
                    f"{PERM_FIX_SH} && /opt/claude-code/bin/claude --version\n",
                    encoding="utf-8",
                )
            _run_checked(_docker_build_cmd(df, CLAUDE_IMAGE, ctx_p))

    if dsh_v0_src is None:
        search_cands: list[Path] = []
        for base_cand in (cvdp_data_root.parent, Path(f"/localdata/{os.environ.get('USER', '')}")):
            if base_cand.is_dir():
                search_cands.append(base_cand / "hb-alw-dsh-formal-01/scenario/harness")
                search_cands.extend(sorted(base_cand.glob("hb-alw-*/scenario/harness")))
        search_cands.extend(sorted(Path.home().glob("hb_alw*/shared/dsh-v0-stock")))
        for cand in search_cands:
            if (cand / "product/packages").is_dir() and (cand / "start").is_file():
                dsh_v0_src = cand.resolve()
                break

    dsh_stock_dir = cvdp_data_root / "shared" / "dsh-v0-stock"
    if not _docker_has_image(DSH_IMAGE) or not (dsh_stock_dir / "product").is_dir():
        donor = dsh_donor if (dsh_donor and _docker_has_image(dsh_donor)) else _auto_detect_dsh_donor()
        print(f"  [build] Building {DSH_IMAGE} and stock DSH v0 harness (donor={donor or 'npm'}) ...")
        with tempfile.TemporaryDirectory(prefix="hb-cvdp-dsh-") as ctx:
            ctx_p = Path(ctx)
            shutil.copytree(repo_root / "src/harness_builder/products/dsh/install", ctx_p / "install")
            if dsh_v0_src and (dsh_v0_src / "product/packages").is_dir():
                shutil.copytree(dsh_v0_src / "product", ctx_p / "host_stock_product", symlinks=False)
            else:
                (ctx_p / "host_stock_product").mkdir()
            df = ctx_p / "Dockerfile"
            if donor:
                df.write_text(
                    f"FROM {donor} AS donor\nFROM {SIM_IMAGE}\n"
                    "COPY --from=donor /opt/hb-dsh /opt/hb-dsh\n"
                    "COPY install /opt/hb-dsh/install\n"
                    "COPY host_stock_product /tmp/host_stock_product\n"
                    "RUN set -eux; "
                    "if [ -x /opt/hb-dsh/bin/node ] && [ ! -e /usr/local/bin/node ]; then "
                    "ln -s /opt/hb-dsh/bin/node /usr/local/bin/node; fi; "
                    "CLI=''; "
                    "for cand in /opt/hb-dsh/lib/node_modules/@deepseek-ai/dsh /opt/hb-dsh/runtime /opt/hb-dsh/node_modules/@deepseek-ai/dsh; do "
                    "if [ -f \"$cand/package.json\" ]; then CLI=\"$cand\"; break; fi; done; "
                    "if [ -z \"$CLI\" ]; then "
                    "P=$(find /opt/hb-dsh -maxdepth 5 -name package.json -exec grep -l '\"@deepseek-ai/dsh\"' {} + 2>/dev/null | head -n 1 || true); "
                    "[ -n \"$P\" ] && CLI=$(dirname \"$P\"); fi; "
                    "test -n \"$CLI\"; "
                    "if [ ! -x /opt/hb-dsh/bin/dsh-from-snapshot ]; then "
                    "printf '#!/bin/sh\\nexec /opt/hb-dsh/bin/node /opt/hb-dsh/install/run.mjs %s \"$@\"\\n' \"$CLI\" > /opt/hb-dsh/bin/dsh-from-snapshot && "
                    "chmod 0755 /opt/hb-dsh/bin/dsh-from-snapshot; fi; "
                    "mkdir -p /opt/hb-dsh-stock; "
                    "if [ -d /tmp/host_stock_product/packages ]; then "
                    "cp -a /tmp/host_stock_product /opt/hb-dsh-stock/product; "
                    "else "
                    "/opt/hb-dsh/bin/node /opt/hb-dsh/install/prepare.mjs --npm \"$CLI\" /opt/hb-dsh-stock/product; "
                    "fi; "
                    "rm -rf /tmp/host_stock_product; "
                    f"{PERM_FIX_SH}; "
                    "HB_HARNESS=/opt/hb-dsh-stock /opt/hb-dsh/bin/dsh-from-snapshot --version\n",
                    encoding="utf-8",
                )
            else:
                df.write_text(
                    f"FROM {SIM_IMAGE}\n"
                    "RUN curl --retry 6 --retry-delay 2 --retry-all-errors --http1.1 -fsSL https://deb.nodesource.com/setup_24.x | bash - && "
                    "apt-get install -y --no-install-recommends nodejs && rm -rf /var/lib/apt/lists/*\n"
                    "COPY install /opt/hb-dsh/install\n"
                    "RUN set -eux; mkdir -p /tmp/dsh-pack /opt/hb-dsh/bin /opt/hb-dsh-stock; "
                    f"npm pack --pack-destination=/tmp/dsh-pack {DSH_NPM}; "
                    "TGZ=$(ls /tmp/dsh-pack/*.tgz); "
                    f"GOT=$(openssl dgst -sha512 -binary \"$TGZ\" | openssl base64 -A); test \"$GOT\" = '{DSH_SRI}'; "
                    "npm install --global --no-audit --no-fund --prefix /opt/hb-dsh \"$TGZ\"; rm -rf /tmp/dsh-pack; "
                    "cp -L $(command -v node) /opt/hb-dsh/bin/node; "
                    "CLI=/opt/hb-dsh/lib/node_modules/@deepseek-ai/dsh; "
                    "printf '#!/bin/sh\\nexec /opt/hb-dsh/bin/node %s/lib/bin.js \"$@\"\\n' \"$CLI\" > /opt/hb-dsh/bin/dsh; "
                    "printf '#!/bin/sh\\nexec /opt/hb-dsh/bin/node /opt/hb-dsh/install/run.mjs %s \"$@\"\\n' \"$CLI\" > /opt/hb-dsh/bin/dsh-from-snapshot; "
                    "chmod 0755 /opt/hb-dsh/bin/node /opt/hb-dsh/bin/dsh /opt/hb-dsh/bin/dsh-from-snapshot; "
                    "/opt/hb-dsh/bin/node /opt/hb-dsh/install/prepare.mjs --npm \"$CLI\" /opt/hb-dsh-stock/product; "
                    f"{PERM_FIX_SH}; "
                    "HB_HARNESS=/opt/hb-dsh-stock /opt/hb-dsh/bin/dsh-from-snapshot --version\n",
                    encoding="utf-8",
                )
            if not _docker_has_image(DSH_IMAGE):
                _run_checked(_docker_build_cmd(df, DSH_IMAGE, ctx_p))

        if not (dsh_stock_dir / "product").is_dir():
            if dsh_stock_dir.exists():
                shutil.rmtree(dsh_stock_dir)
            if dsh_v0_src and (dsh_v0_src / "product").is_dir():
                shutil.copytree(dsh_v0_src, dsh_stock_dir, symlinks=False)
            else:
                dsh_stock_dir.mkdir(parents=True, exist_ok=True)
                cid = subprocess.check_output(["docker", "create", DSH_IMAGE], text=True).strip()
                try:
                    subprocess.run(["docker", "cp", f"{cid}:/opt/hb-dsh-stock/product", str(dsh_stock_dir / "product")], check=True)
                finally:
                    subprocess.run(["docker", "rm", "-fv", cid], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                manifest_txt = (repo_root / "src/harness_builder/products/dsh/harness/MANIFEST.md").read_text("utf-8")
                (dsh_stock_dir / "MANIFEST.md").write_text(
                    manifest_txt.replace("/opt/hb/launch.py", "/opt/harness/bin/launch.py"), encoding="utf-8"
                )
                start_p = dsh_stock_dir / "start"
                start_p.write_text("#!/bin/sh\nexec python3 -B /opt/harness/bin/launch.py\n", encoding="utf-8")
                start_p.chmod(0o755)

    return {
        "sim_image_id": subprocess.check_output(["docker", "image", "inspect", "--format", "{{.Id}}", SIM_IMAGE], text=True).strip(),
        "claude_image_id": subprocess.check_output(["docker", "image", "inspect", "--format", "{{.Id}}", CLAUDE_IMAGE], text=True).strip(),
        "dsh_image_id": subprocess.check_output(["docker", "image", "inspect", "--format", "{{.Id}}", DSH_IMAGE], text=True).strip(),
    }
