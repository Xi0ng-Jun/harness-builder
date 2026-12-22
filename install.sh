#!/bin/sh
set -eu
unset CDPATH

HB_ACTION="install"
HB_ARCHIVE="${HB_ARCHIVE:-}"
HB_HOME="${HB_HOME:-${HOME:-}/.local/share/harness-builder}"
HB_BIN_DIR="${HB_BIN_DIR:-${HOME:-}/.local/bin}"
SCRIPT_DIR=""
CWD=""
DEFAULT_ARCHIVE=""
TMP_DIR=""
HOME_CREATED=0
LINK_CREATED=0
INSTALL_COMMITTED=0
BIN_LINK=""

print_help() {
    cat <<'EOF'
harness-builder (hb-host) 本地离线安装脚本

用法:
  install.sh [--archive PATH]
  install.sh --uninstall
  install.sh --help

选项:
  --archive PATH    本地离线 tar.gz 包路径（旁边必须有同名 .sha256 校验文件）
                    默认查找脚本目录或当前目录下 dist-release/hb-*.tar.gz，或使用 HB_ARCHIVE
  --uninstall       卸载当前安装，只移除本安装创建的目录与 hb-host 软链接
  -h, --help        显示此帮助信息

环境变量:
  HB_ARCHIVE        同 --archive
  HB_HOME           安装目录（默认：$HOME/.local/share/harness-builder）
  HB_BIN_DIR        hb-host 软链接目录（默认：$HOME/.local/bin）

说明：无需 root；完全离线；不修改任何 shell 配置。
EOF
}

die() {
    printf '错误：%s\n' "$1" >&2
    exit "${2:-1}"
}

cleanup() {
    if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
        rm -rf -- "$TMP_DIR" 2>/dev/null || true
    fi
    if [ "$INSTALL_COMMITTED" -ne 1 ]; then
        if [ "$LINK_CREATED" -eq 1 ] && [ -n "$BIN_LINK" ] && [ -L "$BIN_LINK" ]; then
            rm -f -- "$BIN_LINK" 2>/dev/null || true
        fi
        if [ "$HOME_CREATED" -eq 1 ] && [ -d "$HB_HOME" ] && [ ! -L "$HB_HOME" ]; then
            rm -rf -- "$HB_HOME" 2>/dev/null || true
        fi
    fi
}

strip_trailing_slashes() {
    _val="$1"
    while [ "$_val" != "/" ] && [ "${_val%/}" != "$_val" ]; do
        _val="${_val%/}"
    done
    printf '%s\n' "$_val"
}

resolve_dir_path() {
    _path="$1"
    _path="$(strip_trailing_slashes "$_path")"
    if [ -z "$_path" ]; then
        return 1
    fi
    if [ -d "$_path" ]; then
        (CDPATH='' cd -P -- "$_path" >/dev/null 2>&1 && pwd)
        return $?
    fi
    _parent="$(dirname -- "$_path")"
    _base="$(basename -- "$_path")"
    case "$_base" in
        ''|.|..)
            return 1
            ;;
    esac
    case "$_parent" in
        '') _parent="." ;;
    esac
    if [ -d "$_parent" ]; then
        _abs_parent="$(CDPATH='' cd -P -- "$_parent" >/dev/null 2>&1 && pwd)" || return 1
        printf '%s/%s\n' "${_abs_parent%/}" "$_base"
        return 0
    fi
    case "$_path" in
        /*) printf '%s\n' "$_path" ;;
        *) printf '%s/%s\n' "$CWD" "$_path" ;;
    esac
}

normalize_paths() {
    _make_parent="$1"
    HB_HOME="$(strip_trailing_slashes "$HB_HOME")"
    HB_BIN_DIR="$(strip_trailing_slashes "$HB_BIN_DIR")"
    case "$HB_HOME" in
        ''|/)
            die "HB_HOME 路径无效：${HB_HOME:-<空>}"
            ;;
    esac
    case "$HB_BIN_DIR" in
        '')
            die "HB_BIN_DIR 路径不能为空。"
            ;;
    esac
    if [ "$_make_parent" -eq 1 ]; then
        _parent="$(dirname -- "$HB_HOME")"
        mkdir -p -- "$_parent" || die "无法创建安装父目录：$_parent"
    fi
    HB_HOME="$(resolve_dir_path "$HB_HOME")" || die "无法解析 HB_HOME：${HB_HOME:-<空>}"
    HB_BIN_DIR="$(resolve_dir_path "$HB_BIN_DIR")" || die "无法解析 HB_BIN_DIR：${HB_BIN_DIR:-<空>}"
    if [ -z "$HB_HOME" ] || [ "$HB_HOME" = "/" ]; then
        die "HB_HOME 路径无效：${HB_HOME:-<空>}"
    fi
    if [ "$HB_HOME" = "$HB_BIN_DIR" ]; then
        die "HB_HOME 不能与 HB_BIN_DIR 相同，请指定独立目录。" 2
    fi
}

parse_args() {
    while [ "$#" -gt 0 ]; do
        case "$1" in
            --archive)
                if [ "$#" -lt 2 ] || [ -z "${2:-}" ]; then
                    die "--archive 需要提供 tar.gz 路径。" 2
                fi
                HB_ARCHIVE="$2"
                shift 2
                ;;
            --archive=*)
                HB_ARCHIVE="${1#--archive=}"
                if [ -z "$HB_ARCHIVE" ]; then
                    die "--archive= 不能为空。" 2
                fi
                shift
                ;;
            --uninstall)
                HB_ACTION="uninstall"
                shift
                ;;
            -h|--help)
                print_help
                exit 0
                ;;
            *)
                die "未知参数：$1（运行 install.sh --help 查看可用选项）。" 2
                ;;
        esac
    done
}

try_default_dir() {
    _dir="$1"
    if [ -z "$_dir" ] || [ ! -d "$_dir" ]; then
        return 1
    fi
    _count=0
    _candidate=""
    for _f in "$_dir"/hb-*.tar.gz; do
        [ -f "$_f" ] || continue
        _count=$((_count + 1))
        _candidate="$_f"
    done
    if [ "$_count" -eq 1 ]; then
        DEFAULT_ARCHIVE="$_candidate"
        return 0
    fi
    if [ "$_count" -gt 1 ]; then
        die "目录中存在多个离线包，请用 --archive 指定：$_dir" 2
    fi
    return 1
}

find_default_archive() {
    DEFAULT_ARCHIVE=""
    if [ -n "$SCRIPT_DIR" ]; then
        try_default_dir "$SCRIPT_DIR/dist-release/static" && return 0
        try_default_dir "$SCRIPT_DIR/dist-release" && return 0
        try_default_dir "$SCRIPT_DIR" && return 0
    fi
    try_default_dir "$CWD/dist-release/static" && return 0
    try_default_dir "$CWD/dist-release" && return 0
    try_default_dir "$CWD" && return 0
    return 1
}

resolve_archive() {
    if [ -z "$HB_ARCHIVE" ]; then
        find_default_archive || die "未找到离线包。请用 --archive 指定 hb-*-linux-amd64-static.tar.gz。" 1
        HB_ARCHIVE="$DEFAULT_ARCHIVE"
    fi
    if [ ! -f "$HB_ARCHIVE" ]; then
        die "找不到本地离线包：$HB_ARCHIVE"
    fi
    _a_dir="$(dirname -- "$HB_ARCHIVE")"
    _a_base="$(basename -- "$HB_ARCHIVE")"
    _a_abs="$(CDPATH='' cd -P -- "$_a_dir" >/dev/null 2>&1 && pwd)" \
        || die "无法访问离线包目录：$_a_dir"
    HB_ARCHIVE="${_a_abs%/}/$_a_base"
}

verify_archive() {
    _sha_file="${HB_ARCHIVE}.sha256"
    if [ ! -f "$_sha_file" ]; then
        die "缺少校验文件：$_sha_file（离线包旁边必须提供同名 .sha256）。"
    fi
    _expected="$(awk 'NF { gsub(/\r/, "", $1); print tolower($1); exit }' "$_sha_file")"
    case "$_expected" in
        ''|*[!0-9a-f]*)
            die "校验文件格式无效：$_sha_file"
            ;;
    esac
    if [ "${#_expected}" -ne 64 ]; then
        die "校验文件格式无效：$_sha_file"
    fi

    _actual=""
    if command -v sha256sum >/dev/null 2>&1; then
        _actual="$(sha256sum -- "$HB_ARCHIVE" | awk '{print tolower($1)}')" \
            || die "无法计算 SHA-256：$HB_ARCHIVE"
    elif command -v shasum >/dev/null 2>&1; then
        _actual="$(shasum -a 256 -- "$HB_ARCHIVE" | awk '{print tolower($1)}')" \
            || die "无法计算 SHA-256：$HB_ARCHIVE"
    elif command -v openssl >/dev/null 2>&1; then
        _actual="$(openssl dgst -sha256 "$HB_ARCHIVE" | awk '{print tolower($NF)}')" \
            || die "无法计算 SHA-256：$HB_ARCHIVE"
    else
        die "缺少可用的 SHA-256 校验工具（需要 sha256sum、shasum 或 openssl）。"
    fi
    if [ -z "$_actual" ] || [ "$_actual" != "$_expected" ]; then
        die "SHA-256 校验失败：$HB_ARCHIVE"
    fi
}

validate_archive_paths() {
    _list_file="$1"
    awk '
        {
            line = $0
            sub(/\r$/, "", line)
            if (line == "") next
            if (line ~ /^\//) { bad = 1; exit }
            n = split(line, parts, "/")
            for (i = 1; i <= n; i++) {
                if (parts[i] == "..") { bad = 1; exit }
            }
            count++
        }
        END {
            if (bad || count == 0) exit 1
        }
    ' "$_list_file"
}

extract_archive() {
    TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/hb-install.XXXXXX")" \
        || die "无法创建临时目录。"
    _list_file="$TMP_DIR/archive.list"
    if ! tar -tzf "$HB_ARCHIVE" > "$_list_file" 2>/dev/null; then
        die "无法读取离线包：$HB_ARCHIVE"
    fi
    if ! validate_archive_paths "$_list_file"; then
        die "离线包路径无效或为空：$HB_ARCHIVE"
    fi
    _extract_dir="$TMP_DIR/extract"
    mkdir -p -- "$_extract_dir"
    if ! tar -xzf "$HB_ARCHIVE" -C "$_extract_dir" >/dev/null 2>&1; then
        die "解压离线包失败：$HB_ARCHIVE"
    fi

    _pkg_root=""
    if [ -f "$_extract_dir/hb-host" ]; then
        _pkg_root="$_extract_dir"
    else
        _count=0
        for _entry in "$_extract_dir"/*; do
            if [ ! -e "$_entry" ] && [ ! -L "$_entry" ]; then
                continue
            fi
            _count=$((_count + 1))
            if [ -d "$_entry" ] && [ -f "$_entry/hb-host" ]; then
                _pkg_root="$_entry"
            fi
        done
        if [ "$_count" -ne 1 ] || [ -z "$_pkg_root" ]; then
            die "离线包结构无效：需要单个顶层目录并包含 hb-host。"
        fi
    fi
    if [ ! -f "$_pkg_root/hb-host" ] || [ ! -x "$_pkg_root/hb-host" ] || [ -L "$_pkg_root/hb-host" ]; then
        die "离线包中缺少可执行的 hb-host。"
    fi
    PKG_ROOT="$_pkg_root"
}

do_install() {
    normalize_paths 1
    resolve_archive
    verify_archive

    if [ -e "$HB_HOME" ] || [ -L "$HB_HOME" ]; then
        die "安装目录已存在，拒绝覆盖：$HB_HOME。请先卸载或指定独立的 HB_HOME。"
    fi
    if [ -e "$HB_BIN_DIR" ] && [ ! -d "$HB_BIN_DIR" ]; then
        die "HB_BIN_DIR 不是目录：$HB_BIN_DIR"
    fi
    BIN_LINK="${HB_BIN_DIR%/}/hb-host"
    if [ -e "$BIN_LINK" ] || [ -L "$BIN_LINK" ]; then
        die "${BIN_LINK} 已由其他安装使用。请指定独立的 HB_HOME 和 HB_BIN_DIR。"
    fi

    extract_archive

    if ! mv -Tn -- "$PKG_ROOT" "$HB_HOME" || [ -e "$PKG_ROOT" ]; then
        die "无法安装到目录：$HB_HOME"
    fi
    HOME_CREATED=1
    if ! printf 'managed-by-hb-install\n' > "$HB_HOME/.hb-install"; then
        die "无法写入安装标记：$HB_HOME/.hb-install"
    fi

    if ! mkdir -p -- "$HB_BIN_DIR"; then
        die "无法创建可执行目录：$HB_BIN_DIR"
    fi
    if ! ln -s "$HB_HOME/hb-host" "$BIN_LINK"; then
        die "无法创建软链接：$BIN_LINK"
    fi
    LINK_CREATED=1

    INSTALL_COMMITTED=1
    printf '安装完成！hb-host 已安装到：%s\n' "$BIN_LINK"
    printf '安装目录：%s\n' "$HB_HOME"
    case ":${PATH:-}:" in
        *":$HB_BIN_DIR:"*)
            printf '现在可以直接运行：hb-host --help\n'
            ;;
        *)
            printf '提示：%s 当前不在 PATH 中，可手动运行：\n' "$HB_BIN_DIR"
            printf '  export PATH="%s:$PATH"\n' "$HB_BIN_DIR"
            ;;
    esac
    printf '未修改任何 shell 配置文件。\n'
    printf '卸载命令：%s --uninstall\n' "$0"
}

do_uninstall() {
    _home_check="$(strip_trailing_slashes "$HB_HOME")"
    if [ -L "$_home_check" ]; then
        die "拒绝卸载链接指向的目录：$_home_check"
    fi
    normalize_paths 0

    bin_link="${HB_BIN_DIR%/}/hb-host"
    if [ -L "$bin_link" ]; then
        _target="$(readlink "$bin_link")"
        if [ "$_target" = "$HB_HOME/hb-host" ]; then
            rm -f -- "$bin_link" || die "无法移除软链接：$bin_link"
        fi
    fi
    if [ -f "$HB_HOME/.hb-install" ] && [ ! -L "$HB_HOME/.hb-install" ] && [ ! -L "$HB_HOME" ] &&
        grep -qx 'managed-by-hb-install' "$HB_HOME/.hb-install"; then
        rm -rf -- "$HB_HOME" || die "无法移除安装目录：$HB_HOME"
    fi
    printf '已完成卸载。保留其他安装和用户文件。\n'
}

main() {
    if [ -f "$0" ]; then
        SCRIPT_DIR="$(CDPATH='' cd -P -- "$(dirname -- "$0")" >/dev/null 2>&1 && pwd || true)"
    fi
    CWD="$(CDPATH='' cd -P -- . >/dev/null 2>&1 && pwd || true)"
    if [ -z "$CWD" ]; then
        CWD="${PWD:-/}"
    fi

    parse_args "$@"

    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM

    if [ "$HB_ACTION" = "uninstall" ]; then
        do_uninstall
        exit 0
    fi

    do_install
}

main "$@"
