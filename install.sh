#!/bin/sh
set -eu
unset CDPATH

HB_REF_ENV_SET=0
if [ -n "${HB_REF:-}" ]; then
    HB_REF_ENV_SET=1
fi
HB_WHEEL_ENV_SET=0
if [ -n "${HB_WHEEL:-}" ]; then
    HB_WHEEL_ENV_SET=1
fi

HB_REPO="${HB_REPO:-Xi0ng-Jun/harness-builder}"
HB_REF="${HB_REF:-main}"
HB_WHEEL="${HB_WHEEL:-}"
HB_HOME="${HB_HOME:-$HOME/.local/share/harness-builder}"
HB_BIN_DIR="${HB_BIN_DIR:-$HOME/.local/bin}"
HB_PYTHON="${HB_PYTHON:-python3}"
HB_ACTION="install"
HB_PROGRAM=0
PROGRAM_MODEL=""
KEY_ENV=""
URL_ENV=""
AUTH=""
RUNTIME_DIR=""
HB_LOCAL_DIR=""
SCRIPT_DIR=""
CLI_LOCAL=0
CLI_WHEEL=0
CLI_REF=0
CLI_REMOTE=0

TMP_DIR=""

cleanup() {
    if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
        rm -rf "$TMP_DIR"
    fi
}

strip_trailing_slashes() {
    val="$1"
    while [ "$val" != "/" ] && [ "${val%/}" != "$val" ]; do
        val="${val%/}"
    done
    printf '%s\n' "$val"
}

print_help() {
    cat <<'EOF'
harness-builder (hb-host) 一键安装脚本

用法:
  install.sh [选项]
  curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/main/install.sh | sh

选项:
  --check                 只读 JSON 盘点安装、依赖、站点和配置变量（不联网，不启动 Docker）
  --program               准备 Python 业务程序所需的 Harbor、镜像、开发运行包和站点（需要 Docker 和网络）
  --model NAME            新站点的默认接入模型名（配合 --program，不填密钥）
  --runtime-dir DIR       复用 DIR/claude-code 运行包（配合 --program）
  --key-env NAME          模型密钥的环境变量名，禁止填值（配合 --program）
  --url-env NAME          模型地址的环境变量名（配合 --program）
  --auth MODE             用户指定的认证协议：x-api-key 或 bearer（配合 --program）
  --local [DIR]           从本地源码目录非可编辑安装（默认：当前脚本所在仓库或当前目录）
  --remote                强制从 GitHub 远端下载安装（即使在本地仓库目录内运行）
  --wheel <PATH_OR_URL>   指定本地 .whl 文件路径或 .whl 下载 URL（支持完全离线安装）
  --ref <GIT_REF>         指定 GitHub 分支或标签（默认：main）
  --uninstall             卸载已安装的 hb-host 软链接与虚拟环境目录
  -h, --help              显示此帮助信息

环境变量:
  HB_WHEEL                同 --wheel
  HB_REF                  同 --ref（默认：main）
  HB_REPO                 GitHub 仓库（默认：Xi0ng-Jun/harness-builder）
  HB_HOME                 虚拟环境安装目录（默认：$HOME/.local/share/harness-builder）
  HB_BIN_DIR              可执行软链接目录（默认：$HOME/.local/bin）
  HB_PYTHON               用于创建虚拟环境的 Python >= 3.12 解释器（默认：python3）
EOF
}

parse_args() {
    while [ "$#" -gt 0 ]; do
        case "$1" in
            --check)
                HB_ACTION=check
                shift
                ;;
            --program)
                HB_PROGRAM=1
                shift
                ;;
            --model|--runtime-dir|--key-env|--url-env|--auth)
                case "${2:-}" in
                    ''|-*) printf '错误：%s 需要一个参数。\n' "$1" >&2; exit 2 ;;
                esac
                case "$1" in
                    --model) PROGRAM_MODEL="$2" ;;
                    --key-env) KEY_ENV="$2" ;;
                    --url-env) URL_ENV="$2" ;;
                    --auth) AUTH="$2" ;;
                    --runtime-dir) RUNTIME_DIR="$2" ;;
                esac
                shift 2
                ;;
            --local)
                CLI_LOCAL=1
                if [ "$#" -ge 2 ]; then
                    case "$2" in
                        '')
                            printf '错误：--local 需要提供非空目录路径。\n' >&2
                            exit 2
                            ;;
                        -*)
                            HB_LOCAL_DIR="${SCRIPT_DIR:-.}"
                            shift
                            ;;
                        *)
                            HB_LOCAL_DIR="$2"
                            shift 2
                            ;;
                    esac
                else
                    HB_LOCAL_DIR="${SCRIPT_DIR:-.}"
                    shift
                fi
                ;;
            --local=*)
                CLI_LOCAL=1
                HB_LOCAL_DIR="${1#--local=}"
                if [ -z "$HB_LOCAL_DIR" ]; then
                    printf '错误：--local= 不能为空。\n' >&2
                    exit 2
                fi
                shift
                ;;
            --remote)
                CLI_REMOTE=1
                shift
                ;;
            --wheel)
                if [ "$#" -lt 2 ] || [ -z "$2" ]; then
                    printf '错误：--wheel 需要提供路径或 URL。\n' >&2
                    exit 2
                fi
                CLI_WHEEL=1
                HB_WHEEL="$2"
                shift 2
                ;;
            --wheel=*)
                HB_WHEEL="${1#--wheel=}"
                if [ -z "$HB_WHEEL" ]; then
                    printf '错误：--wheel= 不能为空。\n' >&2
                    exit 2
                fi
                CLI_WHEEL=1
                shift
                ;;
            --ref)
                if [ "$#" -lt 2 ] || [ -z "$2" ]; then
                    printf '错误：--ref 需要提供分支名或标签名。\n' >&2
                    exit 2
                fi
                CLI_REF=1
                HB_REF="$2"
                shift 2
                ;;
            --ref=*)
                HB_REF="${1#--ref=}"
                if [ -z "$HB_REF" ]; then
                    printf '错误：--ref= 不能为空。\n' >&2
                    exit 2
                fi
                CLI_REF=1
                shift
                ;;
            --uninstall)
                if [ "$HB_ACTION" = check ]; then printf '不能同时检查和卸载。\n' >&2; exit 2; fi
                HB_ACTION="uninstall"
                shift
                ;;
            -h|--help)
                print_help
                exit 0
                ;;
            *)
                printf '错误：未知参数：%s\n' "$1" >&2
                printf '运行 install.sh --help 查看可用选项。\n' >&2
                exit 2
                ;;
        esac
    done
}

do_uninstall() {
    if [ -z "$HB_HOME" ] || [ "$HB_HOME" = "/" ]; then
        printf '错误：拒绝卸载危险的 HB_HOME 路径：%s\n' "${HB_HOME:-<空>}" >&2
        exit 1
    fi
    if [ -z "$HB_BIN_DIR" ]; then
        printf '错误：HB_BIN_DIR 路径不能为空。\n' >&2
        exit 1
    fi

    if [ -d "$HB_HOME" ] && [ ! -L "$HB_HOME" ]; then
        HB_HOME="$(CDPATH='' cd -- "$HB_HOME" >/dev/null && pwd)"
        if [ -z "$HB_HOME" ] || [ "$HB_HOME" = "/" ]; then
            printf '错误：拒绝卸载危险的 HB_HOME 路径：%s\n' "${HB_HOME:-<空>}" >&2
            exit 1
        fi
    fi
    if [ -d "$HB_BIN_DIR" ]; then
        HB_BIN_DIR="$(CDPATH='' cd -- "$HB_BIN_DIR" >/dev/null && pwd)"
    fi

    bin_link="${HB_BIN_DIR%/}/hb-host"
    if [ -L "$HB_HOME" ] || [ -L "$HB_HOME/venv" ]; then
        printf '错误：拒绝卸载链接指向的安装目录。\n' >&2
        exit 1
    fi
    if [ -L "$bin_link" ] && [ "$(readlink "$bin_link")" = "$HB_HOME/venv/bin/hb-host" ]; then
        rm -f "$bin_link"
    fi
    if [ -f "$HB_HOME/venv/pyvenv.cfg" ] && [ -f "$HB_HOME/venv/bin/hb-host" ]; then
        rm -rf "$HB_HOME/venv"
        rmdir "$HB_HOME" 2>/dev/null || true
    fi
    printf '已完成卸载检查。保留站点、运行包和其他安装。\n'
}

check_python() {
    case "$HB_PYTHON" in
        */*)
            if [ ! -x "$HB_PYTHON" ]; then
                printf '错误：找不到可执行的 Python 解释器：%s（需要 Python >= 3.12）。\n' "$HB_PYTHON" >&2
                exit 1
            fi
            ;;
        *)
            if ! command -v "$HB_PYTHON" >/dev/null 2>&1; then
                printf '错误：未找到 %s，需要 Python >= 3.12。可通过 HB_PYTHON 指定解释器路径。\n' "$HB_PYTHON" >&2
                exit 1
            fi
            ;;
    esac

    py_ver=""
    if ! py_ver="$("$HB_PYTHON" -c 'import sys; print("%d.%d" % sys.version_info[:2]); raise SystemExit(0 if sys.version_info >= (3, 12) else 1)' </dev/null 2>/dev/null)"; then
        printf '错误：需要 Python >= 3.12（当前 %s 版本为 %s）。请通过 HB_PYTHON 指定 Python 3.12+ 路径。\n' "$HB_PYTHON" "${py_ver:-未知}" >&2
        exit 1
    fi

    cr="$(printf '\r')"
    while [ -n "$py_ver" ]; do
        case "$py_ver" in
            *"$cr"|*' '|*'	')
                py_ver="${py_ver%?}"
                ;;
            *)
                break
                ;;
        esac
    done

    case "$py_ver" in
        *.*)
            ;;
        *)
            printf '错误：需要 Python >= 3.12（无法解析 %s 输出的版本：%s）。\n' "$HB_PYTHON" "${py_ver:-未知}" >&2
            exit 1
            ;;
    esac

    py_major="${py_ver%%.*}"
    py_minor="${py_ver#*.}"
    py_minor="${py_minor%%.*}"
    case "$py_major" in
        ''|*[!0-9]*)
            printf '错误：需要 Python >= 3.12（无法解析 %s 输出的版本：%s）。\n' "$HB_PYTHON" "$py_ver" >&2
            exit 1
            ;;
    esac
    case "$py_minor" in
        ''|*[!0-9]*)
            printf '错误：需要 Python >= 3.12（无法解析 %s 输出的版本：%s）。\n' "$HB_PYTHON" "$py_ver" >&2
            exit 1
            ;;
    esac
    if [ "$py_major" -lt 3 ] || { [ "$py_major" -eq 3 ] && [ "$py_minor" -lt 12 ]; }; then
        printf '错误：需要 Python >= 3.12（当前 %s 版本为 %s）。请通过 HB_PYTHON 指定 Python 3.12+ 路径。\n' "$HB_PYTHON" "$py_ver" >&2
        exit 1
    fi
}

install_from_wheel() {
    venv_py="$1"
    is_url="$2"

    if [ "$is_url" -eq 0 ]; then
        "$venv_py" -m pip install --no-index --no-deps --force-reinstall "$HB_WHEEL" </dev/null
        return
    fi

    wheel_no_frag="${HB_WHEEL%%#*}"
    wheel_no_query="${wheel_no_frag%%\?*}"
    wheel_name="$(basename "$wheel_no_query")"
    case "$wheel_name" in
        *.whl)
            if command -v curl >/dev/null 2>&1; then
                curl -fsSL "$HB_WHEEL" -o "$TMP_DIR/$wheel_name" </dev/null
                "$venv_py" -m pip install --no-index --no-deps --force-reinstall "$TMP_DIR/$wheel_name" </dev/null
            else
                "$venv_py" -m pip install --no-deps --force-reinstall "$HB_WHEEL" </dev/null
            fi
            ;;
        *)
            "$venv_py" -m pip install --no-deps --force-reinstall "$HB_WHEEL" </dev/null
            ;;
    esac
}

pip_install_source_dir() {
    venv_py="$1"
    pkg_dir="$2"

    if "$venv_py" -c 'import setuptools' </dev/null >/dev/null 2>&1; then
        "$venv_py" -m pip install --no-deps --no-build-isolation --force-reinstall "$pkg_dir" </dev/null
        return $?
    fi

    st_site="$("$HB_PYTHON" -c 'import pathlib, setuptools; print(pathlib.Path(setuptools.__file__).resolve().parent.parent)' </dev/null 2>/dev/null || true)"
    if [ -n "$st_site" ] && [ -d "$st_site" ]; then
        if PYTHONPATH="${st_site}${PYTHONPATH:+:$PYTHONPATH}" "$venv_py" -m pip install --no-deps --no-build-isolation --force-reinstall "$pkg_dir" </dev/null; then
            return 0
        fi
    fi

    "$venv_py" -m pip install --no-deps --force-reinstall "$pkg_dir" </dev/null
}

install_from_local() {
    venv_py="$1"
    src_dir="$2"
    stage_dir="$TMP_DIR/src-pkg"

    printf '正在从本地源码目录安装: %s\n' "$src_dir"
    "$HB_PYTHON" -c '
import os, pathlib, shutil, stat, sys
src, dst = pathlib.Path(sys.argv[1]), pathlib.Path(sys.argv[2])
dst.mkdir(parents=True, exist_ok=True)
shutil.copy2(src / "pyproject.toml", dst / "pyproject.toml")
guide = src / "skills/hb-operator/SKILL.md"
if guide.is_file():
    (dst / "skills/hb-operator").mkdir(parents=True)
    shutil.copy2(guide, dst / "skills/hb-operator/SKILL.md")
readme = src / "README.md"
if readme.is_file():
    shutil.copy2(readme, dst / "README.md")
shutil.copytree(
    src / "src",
    dst / "src",
    ignore=shutil.ignore_patterns("__pycache__", "*.pyc", "*.egg-info"),
)
for root, _dirs, files in os.walk(dst):
    os.chmod(root, os.stat(root).st_mode | stat.S_IWUSR | stat.S_IRUSR | stat.S_IXUSR)
    for name in files:
        p = os.path.join(root, name)
        if not os.path.islink(p):
            os.chmod(p, os.stat(p).st_mode | stat.S_IWUSR | stat.S_IRUSR)
' "$src_dir" "$stage_dir" </dev/null

    pip_install_source_dir "$venv_py" "$stage_dir"
}

install_from_source() {
    venv_py="$1"

    case "$HB_REF" in
        v*)
            tar_url="https://github.com/${HB_REPO}/archive/refs/tags/${HB_REF}.tar.gz"
            ;;
        *)
            tar_url="https://github.com/${HB_REPO}/archive/refs/heads/${HB_REF}.tar.gz"
            ;;
    esac

    tar_installed=0
    if command -v curl >/dev/null 2>&1 && command -v tar >/dev/null 2>&1; then
        mkdir -p "$TMP_DIR/src"
        if curl -fsSL "$tar_url" -o "$TMP_DIR/src.tar.gz" </dev/null \
            && tar -xzf "$TMP_DIR/src.tar.gz" -C "$TMP_DIR/src" </dev/null; then
            extracted_dir=""
            for candidate in "$TMP_DIR/src"/*; do
                if [ -d "$candidate" ] && [ -f "$candidate/pyproject.toml" ]; then
                    extracted_dir="$candidate"
                    break
                fi
            done
            if [ -z "$extracted_dir" ] && [ -f "$TMP_DIR/src/pyproject.toml" ]; then
                extracted_dir="$TMP_DIR/src"
            fi
            if [ -n "$extracted_dir" ]; then
                if pip_install_source_dir "$venv_py" "$extracted_dir"; then
                    tar_installed=1
                fi
            fi
        fi
    fi

    if [ "$tar_installed" -ne 1 ]; then
        printf '源码压缩包下载或安装未成功，正在回退到 git+https 安装...\n' >&2
        if ! command -v git >/dev/null 2>&1; then
            printf '错误：源码压缩包安装失败，且当前环境未安装 git。\n' >&2
            exit 1
        fi
        "$venv_py" -m pip install --no-deps --force-reinstall "git+https://github.com/${HB_REPO}.git@${HB_REF}" </dev/null
    fi
}

main() {
    unset CDPATH
    if [ -f "$0" ] && [ "$(basename -- "$0")" = "install.sh" ]; then
        SCRIPT_DIR="$(CDPATH='' cd -P -- "$(dirname -- "$0")" >/dev/null 2>&1 && pwd || true)"
    fi

    parse_args "$@"
    if [ "$HB_ACTION" = check ]; then
        "$HB_PYTHON" -I -B -c '
import importlib.util, json, os, platform, re, shutil, sys
from pathlib import Path
home, bin_dir, runtime, key, url = sys.argv[1:]
key, url = key or "ANTHROPIC_AUTH_TOKEN", url or "ANTHROPIC_BASE_URL"
if not all(re.fullmatch("[A-Za-z_][A-Za-z0-9_]*", name) for name in (key, url)) or key == url:
    sys.exit("Use distinct environment variable names, never values.")
def executable(path):
    return str(path) if path.is_file() and os.access(path, os.X_OK) else None
tools = {name: shutil.which(name) for name in ("hb-host", "docker", "harbor")}
managed = executable(Path(home) / "venv/bin/hb-host")
bin_link = Path(bin_dir) / "hb-host"
installed = tools["hb-host"] or executable(bin_link) or managed
site = os.getenv("HB_SITE")
places = [Path(site).expanduser()] if site else [Path("site.toml"), Path.home()/".config/harness-builder/site.toml"]
found = next((str(p.resolve()) for p in places if p.is_file()), None)
base = Path(runtime).expanduser() if runtime else Path.home()/".local/share/harness-builder/runtimes"
packages = {name: bool(executable(base/name/"bin"/entry)) for name, entry in (("claude-code", "claude"), ("dsh", "dsh"))}
needs = [n for n, ok in [("python>=3.12", sys.version_info >= (3, 12)), ("venv", importlib.util.find_spec("venv")),
         ("Linux x86_64", sys.platform == "linux" and platform.machine() == "x86_64"), ("docker", tools["docker"]),
         ("HB_SITE", not site or found)] if not ok]
action = "inspect_installation" if installed else "resolve_prerequisites" if needs else "confirm_install"
print(json.dumps(dict(schema_version=1, stage="bootstrap", next_action=action, tools=tools, managed=managed,
    installed=installed, site=found, missing=needs, runtime_dir=str(base), runtimes=packages,
    new_site_defaults={name: bool(os.getenv(name)) for name in (key, url)},
    model_name_configured=bool(os.getenv("HB_INTAKE_MODEL") or os.getenv("ANTHROPIC_MODEL")),
    unchecked=["version compatibility", "daemon", "compose", "site settings", "model reachability"],
    next_command=[installed, "--json", "start"] if installed else None)))
' "$HB_HOME" "$HB_BIN_DIR" "$RUNTIME_DIR" "$KEY_ENV" "$URL_ENV" </dev/null
        exit 0
    fi
    if [ -n "$PROGRAM_MODEL$RUNTIME_DIR$KEY_ENV$URL_ENV$AUTH" ] && [ "$HB_PROGRAM" -ne 1 ]; then
        printf '错误：模型与运行包选项只能与 --program 一起使用。\n' >&2
        exit 2
    fi
    HB_HOME="$(strip_trailing_slashes "$HB_HOME")"
    HB_BIN_DIR="$(strip_trailing_slashes "$HB_BIN_DIR")"

    if [ "$CLI_LOCAL" -eq 1 ] && { [ "$CLI_WHEEL" -eq 1 ] || [ "$HB_WHEEL_ENV_SET" -eq 1 ]; }; then
        printf '错误：--local 不能与 --wheel 或 HB_WHEEL 同时使用。\n' >&2
        exit 2
    fi
    if [ "$CLI_LOCAL" -eq 1 ] && [ "$CLI_REF" -eq 1 ]; then
        printf '错误：--local 不能与 --ref 同时使用。\n' >&2
        exit 2
    fi
    if [ "$CLI_LOCAL" -eq 1 ] && [ "$CLI_REMOTE" -eq 1 ]; then
        printf '错误：--local 不能与 --remote 同时使用。\n' >&2
        exit 2
    fi
    if [ "$CLI_REMOTE" -eq 1 ] && { [ "$CLI_WHEEL" -eq 1 ] || [ "$HB_WHEEL_ENV_SET" -eq 1 ]; }; then
        printf '错误：--remote 不能与 --wheel 或 HB_WHEEL 同时使用。\n' >&2
        exit 2
    fi

    if [ "$HB_ACTION" = "uninstall" ]; then
        do_uninstall
        exit 0
    fi

    if [ "$CLI_LOCAL" -eq 1 ]; then
        if [ ! -d "$HB_LOCAL_DIR" ]; then
            printf '错误：本地源码目录不存在：%s\n' "$HB_LOCAL_DIR" >&2
            exit 1
        fi
        HB_LOCAL_DIR="$(CDPATH='' cd -P -- "$HB_LOCAL_DIR" >/dev/null && pwd)"
    elif [ "$CLI_WHEEL" -eq 0 ] && [ "$CLI_REF" -eq 0 ] && [ "$CLI_REMOTE" -eq 0 ] \
        && [ "$HB_WHEEL_ENV_SET" -eq 0 ] && [ "$HB_REF_ENV_SET" -eq 0 ]; then
        if [ -n "$SCRIPT_DIR" ] \
            && [ -f "$SCRIPT_DIR/src/harness_builder/__init__.py" ] \
            && [ -f "$SCRIPT_DIR/pyproject.toml" ] \
            && grep -Eq '^name[[:space:]]*=[[:space:]]*"harness-builder"' "$SCRIPT_DIR/pyproject.toml"; then
            HB_LOCAL_DIR="$SCRIPT_DIR"
        fi
    fi

    if [ -z "$HB_HOME" ] || [ "$HB_HOME" = "/" ]; then
        printf '错误：HB_HOME 路径无效：%s\n' "${HB_HOME:-<空>}" >&2
        exit 1
    fi
    if [ -z "$HB_BIN_DIR" ]; then
        printf '错误：HB_BIN_DIR 路径不能为空。\n' >&2
        exit 1
    fi

    check_python

    if [ -n "$HB_LOCAL_DIR" ]; then
        if [ ! -f "$HB_LOCAL_DIR/pyproject.toml" ] \
            || ! grep -Eq '^name[[:space:]]*=[[:space:]]*"harness-builder"' "$HB_LOCAL_DIR/pyproject.toml" \
            || [ ! -f "$HB_LOCAL_DIR/src/harness_builder/__init__.py" ]; then
            printf '错误：目录 %s 不是有效的 harness-builder 源码目录（缺少 pyproject.toml 或 src/harness_builder/__init__.py）。\n' "$HB_LOCAL_DIR" >&2
            exit 1
        fi
    fi

    wheel_is_url=0
    if [ -n "$HB_WHEEL" ]; then
        case "$HB_WHEEL" in
            http://*|https://*)
                wheel_is_url=1
                ;;
            *)
                if [ ! -f "$HB_WHEEL" ]; then
                    printf '错误：找不到本地 wheel 文件：%s\n' "$HB_WHEEL" >&2
                    exit 1
                fi
                wheel_dir_part="$(dirname "$HB_WHEEL")"
                wheel_base_part="$(basename "$HB_WHEEL")"
                wheel_abs_dir="$(CDPATH='' cd -- "$wheel_dir_part" >/dev/null && pwd)"
                HB_WHEEL="${wheel_abs_dir%/}/$wheel_base_part"
                ;;
        esac
    fi

    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/hb-install.XXXXXX")"

    mkdir -p -- "$HB_HOME"
    HB_HOME="$(CDPATH='' cd -- "$HB_HOME" >/dev/null && pwd)"
    if [ -z "$HB_HOME" ] || [ "$HB_HOME" = "/" ]; then
        printf '错误：HB_HOME 路径无效：%s\n' "${HB_HOME:-<空>}" >&2
        exit 1
    fi
    if [ "$HB_PROGRAM" -eq 1 ]; then
        docker info >/dev/null || { printf '请先启动 Docker，并确认当前用户能运行 docker info。\n' >&2; exit 1; }
        docker compose version >/dev/null || { printf '请先安装 Docker Compose。\n' >&2; exit 1; }
    fi
    existing="$HB_BIN_DIR/hb-host"
    if [ -e "$existing" ] || [ -L "$existing" ]; then
        if [ ! -L "$existing" ] || [ "$(readlink "$existing")" != "$HB_HOME/venv/bin/hb-host" ]; then
            printf '错误：%s 已由其他安装使用。请指定独立的 HB_HOME 和 HB_BIN_DIR。\n' "$existing" >&2
            exit 1
        fi
    fi
    "$HB_PYTHON" -m venv "$HB_HOME/venv" </dev/null
    venv_py="$HB_HOME/venv/bin/python"

    if [ -n "$HB_WHEEL" ]; then
        install_from_wheel "$venv_py" "$wheel_is_url"
    elif [ -n "$HB_LOCAL_DIR" ]; then
        install_from_local "$venv_py" "$HB_LOCAL_DIR"
    else
        install_from_source "$venv_py"
    fi

    mkdir -p -- "$HB_BIN_DIR"
    HB_BIN_DIR="$(CDPATH='' cd -- "$HB_BIN_DIR" >/dev/null && pwd)"
    bin_link="${HB_BIN_DIR%/}/hb-host"
    if [ -d "$bin_link" ] && [ ! -L "$bin_link" ]; then
        printf '错误：%s 是一个目录，无法创建 hb-host 软链接。\n' "$bin_link" >&2
        exit 1
    fi
    ln -sf "$HB_HOME/venv/bin/hb-host" "$bin_link"

    "$bin_link" --help </dev/null >/dev/null

    if [ "$HB_PROGRAM" -eq 1 ]; then
        if ! command -v harbor >/dev/null 2>&1 && [ ! -x "$HB_HOME/venv/bin/harbor" ]; then
            "$venv_py" -m pip install 'harbor==0.24.0' </dev/null
        fi
        set -- prepare --product claude-code --install --pull-image
        if [ -n "$PROGRAM_MODEL" ]; then set -- "$@" --model "$PROGRAM_MODEL"; fi
        if [ -n "$RUNTIME_DIR" ]; then set -- "$@" --runtime-dir "$RUNTIME_DIR"; fi
        if [ -n "$KEY_ENV" ]; then set -- "$@" --key-env "$KEY_ENV"; fi
        if [ -n "$URL_ENV" ]; then set -- "$@" --url-env "$URL_ENV"; fi
        if [ -n "$AUTH" ]; then set -- "$@" --auth "$AUTH"; fi
        "$bin_link" "$@" </dev/null
        "$bin_link" doctor </dev/null || { printf '环境检查未通过。请根据上面的提示修正后运行 hb-host doctor，无需重新安装。\n' >&2; exit 1; }
        printf '进入可信业务目录：hb-host start 启动接入助手（确认后调用模型），hb-host connect 手动检查，已有 Agent 先读 hb-host guide。\n'
    fi

    printf '安装完成！hb-host 已安装到：%s\n' "$bin_link"
    printf '虚拟环境位置：%s/venv\n' "$HB_HOME"
    case ":${PATH:-}:" in
        *":$HB_BIN_DIR:"*)
            printf '现在可以直接运行：hb-host --help\n'
            ;;
        *)
            printf '提示：%s 当前不在 PATH 中，可运行以下命令将其加入 PATH：\n' "$HB_BIN_DIR"
            printf '  export PATH="%s:$PATH"\n' "$HB_BIN_DIR"
            if [ "$HB_BIN_DIR" != "$HOME/.local/bin" ]; then
                printf '（若使用默认安装目录，对应命令为：export PATH="$HOME/.local/bin:$PATH"）\n'
            fi
            ;;
    esac
    printf '卸载命令：curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/main/install.sh | sh -s -- --uninstall\n'
}

main "$@"
