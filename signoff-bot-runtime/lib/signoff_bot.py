"""Standalone Anthropic Messages CLI agent using Python 3.12 stdlib only."""

from __future__ import annotations

import argparse
import importlib.util
import json
from pathlib import Path
import re
import sys
from typing import Any, Callable
import urllib.error
import urllib.request

VERSION = "0.1.0"
DEFAULT_SYSTEM_PROMPT = (
    "You are a focused engineering assistant. Inspect the task and workspace files "
    "and emit deliverables inside <write_file path=\"relative/path\">content</write_file> tags."
)
DEFAULT_CONFIG: dict[str, Any] = {
    "scan_recursive": False,
    "max_file_chars": 1500,
    "max_turns": 8,
}
WRITE_FILE_RE = re.compile(
    r'<write_file\s+path=(?:"([^"]+)"|\'([^\']+)\')\s*>(.*?)</write_file>',
    re.DOTALL,
)


def normalize_messages_url(base_url: str) -> str:
    """Normalize base URL (strip trailing slashes and one trailing /v1) to .../v1/messages."""
    base = base_url.strip().rstrip("/")
    if base.endswith("/v1"):
        base = base[:-3]
    if not base:
        raise ValueError("base-url must not be empty")
    return f"{base}/v1/messages"


def parse_positive_int(value: str | int, name: str = "value") -> int:
    if isinstance(value, bool):
        raise argparse.ArgumentTypeError(f"{name} must be a positive integer")
    text = str(value).strip()
    if not (text.isascii() and text.isdecimal()):
        raise argparse.ArgumentTypeError(f"{name} must be a positive integer")
    parsed = int(text)
    if parsed <= 0:
        raise argparse.ArgumentTypeError(f"{name} must be > 0")
    return parsed


def load_config(config_dir: Path | None) -> tuple[str, dict[str, Any], Any | None]:
    """Load system_prompt.txt, config.json, and optional plugin.py from config_dir."""
    system_prompt = DEFAULT_SYSTEM_PROMPT
    config = dict(DEFAULT_CONFIG)
    plugin = None
    if config_dir is None:
        return system_prompt, config, plugin

    prompt_file = config_dir / "system_prompt.txt"
    if prompt_file.is_file():
        text = prompt_file.read_text(encoding="utf-8", errors="replace").strip()
        if text:
            system_prompt = text

    cfg_file = config_dir / "config.json"
    if cfg_file.is_file():
        raw = json.loads(cfg_file.read_text(encoding="utf-8"))
        if not isinstance(raw, dict):
            raise ValueError("config.json must be a JSON object")
        if "scan_recursive" in raw:
            if not isinstance(raw["scan_recursive"], bool):
                raise ValueError("config.json scan_recursive must be a boolean")
            config["scan_recursive"] = raw["scan_recursive"]
        if "max_file_chars" in raw:
            config["max_file_chars"] = parse_positive_int(
                raw["max_file_chars"], "max_file_chars"
            )
        if "max_turns" in raw:
            config["max_turns"] = parse_positive_int(raw["max_turns"], "max_turns")

    plugin_file = config_dir / "plugin.py"
    if plugin_file.is_file():
        spec = importlib.util.spec_from_file_location("signoff_bot_plugin", plugin_file)
        if spec is None or spec.loader is None:
            raise ImportError(f"Unable to load plugin from {plugin_file}")
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        plugin = module

    return system_prompt, config, plugin


def scan_workspace_files(
    workdir: Path, scan_recursive: bool, max_file_chars: int
) -> tuple[list[str], str]:
    """Scan top-level (or recursive) regular files in workdir up to max_file_chars."""
    root = workdir.resolve()
    if scan_recursive:
        candidates = sorted(
            (p for p in root.rglob("*") if p.is_file()),
            key=lambda p: p.relative_to(root).as_posix(),
        )
    else:
        candidates = sorted(
            (p for p in root.iterdir() if p.is_file()),
            key=lambda p: p.name,
        )

    scanned: list[str] = []
    sections: list[str] = []
    for path in candidates:
        try:
            resolved = path.resolve()
        except OSError:
            continue
        if not resolved.is_relative_to(root):
            continue
        rel = path.relative_to(root).as_posix()
        scanned.append(rel)
        try:
            raw = path.read_bytes()
        except OSError as exc:
            sections.append(f"### {rel}\n[unreadable: {exc}]")
            continue
        if b"\x00" in raw[:4096]:
            sections.append(f"### {rel}\n[binary file, {len(raw)} bytes]")
            continue
        text = raw.decode("utf-8", errors="replace")
        if len(text) > max_file_chars:
            text = text[:max_file_chars] + "\n... [truncated]"
        sections.append(f"### {rel}\n{text}")

    body = "\n\n".join(sections) if sections else "(no regular files found)"
    return scanned, body


def apply_write_files(workdir: Path, text: str) -> tuple[list[str], list[str]]:
    """Extract <write_file path="...">...</write_file> blocks and write safely inside workdir."""
    root = workdir.resolve()
    written: list[str] = []
    rejected: list[str] = []
    for match in WRITE_FILE_RE.finditer(text):
        rel_path = (match.group(1) or match.group(2) or "").strip()
        content = match.group(3)
        if content.startswith("\r\n"):
            content = content[2:]
        elif content.startswith("\n"):
            content = content[1:]

        if not rel_path or rel_path.startswith(("/", "\\")) or Path(rel_path).is_absolute():
            rejected.append(rel_path or "<empty>")
            continue
        target = (root / rel_path).resolve()
        if target == root or not target.is_relative_to(root):
            rejected.append(rel_path)
            continue

        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content, encoding="utf-8")
        written.append(target.relative_to(root).as_posix())
    return written, rejected


def parse_sse_response(raw_text: str) -> dict[str, Any]:
    """Parse Anthropic SSE stream events into a standard message response dict."""
    blocks: dict[int, dict[str, Any]] = {}
    stop_reason: str | None = None
    usage: dict[str, Any] = {}

    def finalize_block(block: dict[str, Any]) -> None:
        if block.get("type") == "tool_use" and "_partial_json" in block:
            raw_json = block.pop("_partial_json")
            if raw_json.strip():
                try:
                    parsed = json.loads(raw_json)
                    if isinstance(parsed, dict):
                        block["input"] = parsed
                except json.JSONDecodeError:
                    pass

    def handle_event(data_lines: list[str]) -> None:
        nonlocal stop_reason
        if not data_lines:
            return
        payload_text = "\n".join(data_lines).strip()
        if not payload_text or payload_text == "[DONE]":
            return
        event = json.loads(payload_text)
        if not isinstance(event, dict):
            return
        etype = event.get("type")
        if etype == "message_start":
            msg = event.get("message") or {}
            if isinstance(msg, dict):
                if msg.get("stop_reason") is not None:
                    stop_reason = msg.get("stop_reason")
                if isinstance(msg.get("usage"), dict):
                    usage.update(msg["usage"])
                msg_content = msg.get("content")
                if isinstance(msg_content, list):
                    for idx, item in enumerate(msg_content):
                        if isinstance(item, dict):
                            blocks[idx] = dict(item)
        elif etype == "content_block_start":
            idx = int(event.get("index", 0))
            cb = event.get("content_block") or {}
            if isinstance(cb, dict):
                entry = dict(cb)
                if entry.get("type") == "tool_use":
                    entry.setdefault("input", {})
                    entry["_partial_json"] = ""
                blocks[idx] = entry
        elif etype == "content_block_delta":
            idx = int(event.get("index", 0))
            delta = event.get("delta") or {}
            if not isinstance(delta, dict):
                return
            dtype = delta.get("type")
            if dtype == "text_delta":
                if idx not in blocks:
                    blocks[idx] = {"type": "text", "text": ""}
                blocks[idx]["text"] = blocks[idx].get("text", "") + str(
                    delta.get("text", "")
                )
            elif dtype == "input_json_delta":
                if idx not in blocks:
                    blocks[idx] = {
                        "type": "tool_use",
                        "id": "",
                        "name": "",
                        "input": {},
                        "_partial_json": "",
                    }
                blocks[idx]["_partial_json"] = blocks[idx].get(
                    "_partial_json", ""
                ) + str(delta.get("partial_json", ""))
        elif etype == "content_block_stop":
            idx = int(event.get("index", 0))
            if idx in blocks:
                finalize_block(blocks[idx])
        elif etype == "message_delta":
            delta = event.get("delta") or {}
            if isinstance(delta, dict) and delta.get("stop_reason") is not None:
                stop_reason = delta.get("stop_reason")
            if isinstance(event.get("usage"), dict):
                usage.update(event["usage"])

    data_buf: list[str] = []
    for line in raw_text.splitlines():
        if line == "":
            handle_event(data_buf)
            data_buf = []
        elif line.startswith("data:"):
            data_buf.append(line[5:].lstrip(" "))
    if data_buf:
        handle_event(data_buf)

    content: list[dict[str, Any]] = []
    for idx in sorted(blocks):
        finalize_block(blocks[idx])
        content.append(blocks[idx])

    return {
        "type": "message",
        "role": "assistant",
        "content": content,
        "stop_reason": stop_reason,
        "usage": usage,
    }


def post_messages(
    endpoint: str,
    api_key: str,
    payload: dict[str, Any],
    timeout: float = 120.0,
) -> tuple[int, str, dict[str, Any]]:
    """POST to /v1/messages bypassing all env HTTP proxies."""
    body = json.dumps(payload).encode("utf-8")
    headers = {
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
        "Accept-Encoding": "identity",
        "anthropic-version": "2023-06-01",
        "x-api-key": api_key,
        "Authorization": f"Bearer {api_key}",
    }
    req = urllib.request.Request(endpoint, data=body, headers=headers, method="POST")
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(req, timeout=timeout) as resp:
        status = getattr(resp, "status", resp.getcode())
        content_type = (resp.headers.get("Content-Type") or "").lower()
        raw_bytes = resp.read()
    raw_text = raw_bytes.decode("utf-8", errors="replace")
    if "text/event-stream" in content_type:
        return status, "sse", parse_sse_response(raw_text)
    try:
        parsed = json.loads(raw_text)
        if not isinstance(parsed, dict):
            raise ValueError("Expected JSON object response")
        return status, "json", parsed
    except (json.JSONDecodeError, ValueError):
        if "data:" in raw_text:
            return status, "sse", parse_sse_response(raw_text)
        raise


def write_trace(log_dir: Path | None, trace: dict[str, Any]) -> None:
    if log_dir is None:
        return
    log_dir.mkdir(parents=True, exist_ok=True)
    (log_dir / "trace.json").write_text(
        json.dumps(trace, indent=2, sort_keys=False) + "\n",
        encoding="utf-8",
    )


def run_agent(
    *,
    model: str,
    base_url: str,
    api_key: str,
    max_tokens: int,
    config_dir: Path | None,
    workdir: Path,
    log_dir: Path | None,
    task: str,
) -> int:
    endpoint = normalize_messages_url(base_url)
    workdir_resolved = workdir.resolve()
    trace: dict[str, Any] = {
        "version": VERSION,
        "model": model,
        "endpoint": endpoint,
        "max_tokens": max_tokens,
        "workdir": str(workdir_resolved),
        "config_dir": str(config_dir) if config_dir is not None else None,
        "config": dict(DEFAULT_CONFIG),
        "context_source": "default",
        "scanned_files": [],
        "turns": [],
        "written_files": [],
        "errors": [],
    }

    try:
        system_prompt, config, plugin = load_config(config_dir)
        trace["config"] = dict(config)

        build_ctx_fn: Callable[[Path, str], str] | None = (
            getattr(plugin, "build_context", None) if plugin is not None else None
        )
        get_tools_fn: Callable[[Path], tuple[list[dict[str, Any]], Callable[[str, dict[str, Any]], str]]] | None = (
            getattr(plugin, "get_tools", None) if plugin is not None else None
        )
        post_check_fn: Callable[[Path, str], str | None] | None = (
            getattr(plugin, "post_check", None) if plugin is not None else None
        )

        if callable(build_ctx_fn):
            trace["context_source"] = "plugin.build_context"
            initial_user_text = str(build_ctx_fn(workdir_resolved, task))
        else:
            scanned, files_text = scan_workspace_files(
                workdir_resolved,
                bool(config["scan_recursive"]),
                int(config["max_file_chars"]),
            )
            trace["scanned_files"] = scanned
            initial_user_text = (
                f"Task:\n{task.strip()}\n\n"
                f"Workspace files (workdir={workdir_resolved}):\n{files_text}"
            )

        tools_schema: list[dict[str, Any]] = []
        execute_tool_fn: Callable[[str, dict[str, Any]], Any] | None = None
        if callable(get_tools_fn):
            loaded_tools = get_tools_fn(workdir_resolved)
            if not (isinstance(loaded_tools, tuple) and len(loaded_tools) == 2):
                raise ValueError("plugin.get_tools must return (tools_schema, execute_tool_fn)")
            tools_schema, execute_tool_fn = loaded_tools
            if not isinstance(tools_schema, list) or not callable(execute_tool_fn):
                raise ValueError("plugin.get_tools returned invalid tools or executor")

        has_tools = bool(tools_schema and execute_tool_fn is not None)
        has_post_check = callable(post_check_fn)
        effective_max_turns = int(config["max_turns"]) if (has_tools or has_post_check) else 1

        messages: list[dict[str, Any]] = [{"role": "user", "content": initial_user_text}]

        for turn in range(1, effective_max_turns + 1):
            payload: dict[str, Any] = {
                "model": model,
                "max_tokens": max_tokens,
                "system": system_prompt,
                "messages": messages,
            }
            if tools_schema:
                payload["tools"] = tools_schema

            turn_record: dict[str, Any] = {
                "turn": turn,
                "http_status": None,
                "response_format": None,
                "stop_reason": None,
                "usage": {},
                "assistant_text_chars": 0,
                "written_files": [],
                "rejected_writes": [],
                "tool_calls": [],
                "post_check": None,
            }

            try:
                status, resp_format, resp = post_messages(endpoint, api_key, payload)
            except urllib.error.HTTPError as exc:
                err_body = exc.read().decode("utf-8", errors="replace")
                turn_record["http_status"] = exc.code
                trace["turns"].append(turn_record)
                msg = f"HTTP {exc.code} on turn {turn}: {err_body}"
                trace["errors"].append(msg)
                print(msg, file=sys.stderr)
                return 1
            except (urllib.error.URLError, OSError, ValueError, json.JSONDecodeError) as exc:
                trace["turns"].append(turn_record)
                msg = f"Request error on turn {turn}: {type(exc).__name__}: {exc}"
                trace["errors"].append(msg)
                print(msg, file=sys.stderr)
                return 1

            turn_record["http_status"] = status
            turn_record["response_format"] = resp_format
            turn_record["stop_reason"] = resp.get("stop_reason")
            if isinstance(resp.get("usage"), dict):
                turn_record["usage"] = resp["usage"]

            content = resp.get("content")
            if not isinstance(content, list):
                content = []

            text_parts: list[str] = []
            tool_uses: list[dict[str, Any]] = []
            for block in content:
                if not isinstance(block, dict):
                    continue
                btype = block.get("type")
                if btype == "text":
                    text_parts.append(str(block.get("text", "")))
                elif btype == "tool_use":
                    tool_uses.append(block)

            combined_text = "\n".join(text_parts)
            turn_record["assistant_text_chars"] = len(combined_text)
            written, rejected = apply_write_files(workdir_resolved, combined_text)
            turn_record["written_files"] = written
            turn_record["rejected_writes"] = rejected
            trace["written_files"].extend(written)
            if rejected:
                trace["errors"].append(f"Rejected unsafe write paths on turn {turn}: {rejected}")

            if tool_uses and execute_tool_fn is not None:
                if turn >= effective_max_turns:
                    trace["turns"].append(turn_record)
                    break
                messages.append({"role": "assistant", "content": content})
                tool_results: list[dict[str, Any]] = []
                for tu in tool_uses:
                    call_id = str(tu.get("id") or f"call_{turn}_{len(tool_results)}")
                    name = str(tu.get("name") or "")
                    tool_input = tu.get("input")
                    if not isinstance(tool_input, dict):
                        tool_input = {}
                    is_error = False
                    try:
                        raw_out = execute_tool_fn(name, tool_input)
                        out_text = "" if raw_out is None else str(raw_out)
                    except Exception as exc:
                        out_text = f"Tool error ({type(exc).__name__}): {exc}"
                        is_error = True
                    turn_record["tool_calls"].append(
                        {
                            "id": call_id,
                            "name": name,
                            "input": tool_input,
                            "is_error": is_error,
                            "output_chars": len(out_text),
                        }
                    )
                    result_block: dict[str, Any] = {
                        "type": "tool_result",
                        "tool_use_id": call_id,
                        "content": out_text,
                    }
                    if is_error:
                        result_block["is_error"] = True
                    tool_results.append(result_block)
                trace["turns"].append(turn_record)
                messages.append({"role": "user", "content": tool_results})
                continue

            if has_post_check and post_check_fn is not None:
                try:
                    check_err = post_check_fn(workdir_resolved, task)
                except Exception as exc:
                    check_err = f"post_check raised {type(exc).__name__}: {exc}"
                turn_record["post_check"] = check_err
                trace["turns"].append(turn_record)
                if check_err and turn < effective_max_turns:
                    assistant_content = content if content else [{"type": "text", "text": combined_text}]
                    messages.append({"role": "assistant", "content": assistant_content})
                    messages.append(
                        {
                            "role": "user",
                            "content": f"Verification failed:\n{check_err}\nPlease fix the deliverable and try again.",
                        }
                    )
                    continue
                break

            trace["turns"].append(turn_record)
            break

        return 0
    except Exception as exc:
        msg = f"Fatal error: {type(exc).__name__}: {exc}"
        trace["errors"].append(msg)
        print(msg, file=sys.stderr)
        return 1
    finally:
        write_trace(log_dir, trace)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="signoff-bot")
    parser.add_argument("--version", action="version", version=f"%(prog)s {VERSION}")
    parser.add_argument("--model", required=True, help="Model name")
    parser.add_argument("--base-url", required=True, help="Base URL for Anthropic Messages API")
    parser.add_argument("--api-key", required=True, help="API key")
    parser.add_argument(
        "--max-tokens",
        type=lambda v: parse_positive_int(v, "--max-tokens"),
        default=4096,
        help="Positive integer max_tokens (default: 4096)",
    )
    parser.add_argument("--config-dir", type=Path, default=None, help="Harness config directory")
    parser.add_argument("--workdir", type=Path, default=Path("."), help="Target working directory")
    parser.add_argument("--log-dir", type=Path, default=None, help="Diagnostics log directory")
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    task = sys.stdin.read()
    return run_agent(
        model=args.model,
        base_url=args.base_url,
        api_key=args.api_key,
        max_tokens=args.max_tokens,
        config_dir=args.config_dir,
        workdir=args.workdir,
        log_dir=args.log_dir,
        task=task,
    )
