#!/usr/bin/env python3
"""Standalone HTTP connector between hb-host experience exports and Experience Memory.

This script is intentionally decoupled from hb-host: it only reads local export
artifacts (``records.jsonl`` or plain note directories), talks to an external
Experience Memory HTTP service, and writes a plain local directory that hb-host
can consume as ``--memory-pack`` or as inherited experience material.

Only Python 3.10+ standard library modules are used.

Configuration
-------------
* URL: ``--url`` or ``EXPERIENCE_MEMORY_URL`` (default ``http://127.0.0.1:8765``)
* Token: ``--token-env VAR`` or ``EXPERIENCE_MEMORY_TOKEN``.  The token is only
  sent in the ``Authorization: Bearer ...`` header; it is never logged or
  written to disk.
* Proxy bypass: loopback / private targets, ``--no-proxy``, or
  ``EXPERIENCE_MEMORY_NO_PROXY=1`` bypass ``HTTP_PROXY`` / ``HTTPS_PROXY``.
"""

from __future__ import annotations

import argparse
import copy
import hashlib
import ipaddress
import json
import os
import re
import socket
import stat
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Iterable, Sequence

DEFAULT_URL = "http://127.0.0.1:8765"
DEFAULT_TOKEN_ENV = "EXPERIENCE_MEMORY_TOKEN"
DEFAULT_TASK_TYPE = "misc.general"
BATCH_SIZE = 50

ALLOWED_TOP_LEVEL = {
    "content",
    "experience_type",
    "task_type",
    "task_type_confidence",
    "task_type_source",
    "title",
    "scope",
    "granularity",
    "tool",
    "step_ref",
    "tags",
    "trigger",
    "steps",
    "error_signature",
    "resolution",
    "evidence",
    "confidence",
    "verified",
    "source",
    "expires_at",
    "metadata",
    "infer",
    "dedupe",
    "client_request_id",
}
EXPERIENCE_TYPES = {"fact", "procedure", "pitfall", "decision", "preference", "result", "note"}
GRANULARITIES = {"task", "step", "tool_call"}
TASK_TYPE_SOURCES = {"explicit", "classifier", "import"}
DEDUPE_VALUES = {"semantic", "none"}
SCOPE_KEYS = {"project_id", "agent_id", "run_id", "user_id"}
SOURCE_KEYS = {"kind", "ref"}
SOURCE_KINDS = {"agent_session", "manual", "import"}
EVIDENCE_KEYS = {"commands", "files", "logs", "urls"}
TOOL_KEYS = {"name", "operation", "version"}
VERDICTS = {"useful", "useless", "wrong", "outdated", "scope_violation"}
TARGET_KINDS = {"memory", "case", "principle"}

TASK_TYPE_RE = re.compile(r"^[a-z0-9_-]+(\.[a-z0-9_-]+)+$")
SECRET_SK_RE = re.compile(r"\bsk-[A-Za-z0-9_-]{12,}")
SECRET_EM_RE = re.compile(r"\bem_[A-Za-z0-9_-]{12,}")
BEARER_RE = re.compile(r"(?i)\bBearer\s+\S+")
FENCE_BLOCK_RE = re.compile(r"(?ms)^[ \t]*(`{3,}|~{3,})[^\n]*\n.*?^[ \t]*\1[ \t]*$")
FENCE_INLINE_RE = re.compile(r"```[\s\S]*?```")
HEADING_RE = re.compile(r"^(\s{0,3})(#{1,6})\s+(.*)$")
BULLET_RE = re.compile(r"^\s*(?:[-*+]|\d+[.)])\s+(.+?)\s*$")
CHECKBOX_RE = re.compile(r"^\s*[-*+]\s+\[[ xX]\]\s+(.+?)\s*$")
SAFE_PATH_SEGMENT_RE = re.compile(r"^[A-Za-z0-9._-]+$")


class CliError(Exception):
    """User-facing validation or usage error."""


class ConnectorError(Exception):
    """Network or remote API error."""

    def __init__(
        self,
        message: str,
        *,
        status: int | None = None,
        code: str | None = None,
        details: Any = None,
        request_id: str | None = None,
        retryable: bool | None = None,
    ) -> None:
        super().__init__(message)
        self.message = message
        self.status = status
        self.code = code
        self.details = details
        self.request_id = request_id
        self.retryable = retryable

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {"message": self.message}
        if self.status is not None:
            out["status"] = self.status
        if self.code is not None:
            out["code"] = self.code
        if self.details is not None:
            out["details"] = self.details
        if self.request_id is not None:
            out["request_id"] = self.request_id
        if self.retryable is not None:
            out["retryable"] = self.retryable
        return out


class RecordSkipped(Exception):
    """A source record could not produce a non-empty AddItemInput."""


# ---------------------------------------------------------------------------
# Small helpers
# ---------------------------------------------------------------------------


def _reject_json_constant(value: str) -> Any:
    raise ValueError(f"invalid JSON constant: {value}")


def strict_json_loads(text: str) -> Any:
    return json.loads(text, parse_constant=_reject_json_constant)


def truncate(text: str, limit: int) -> str:
    if text is None:
        return ""
    return text if len(text) <= limit else text[:limit]


def first_nonempty_str(*values: Any) -> str:
    for value in values:
        if isinstance(value, str) and value.strip():
            return value.strip()
    return ""


def is_number(value: Any) -> bool:
    return isinstance(value, (int, float)) and not isinstance(value, bool)


def env_flag(name: str) -> bool:
    return os.environ.get(name, "").strip().lower() in {"1", "true", "yes", "on"}


def strip_code_fences(text: str) -> str:
    if not isinstance(text, str):
        return ""
    out = FENCE_BLOCK_RE.sub("[code snippet omitted]", text)
    out = FENCE_INLINE_RE.sub("[code snippet omitted]", out)
    return out


def scrub_text(
    text: Any,
    redact_terms: Sequence[str] = (),
    token: str | None = None,
) -> Any:
    """Remove credential-looking substrings and explicitly requested terms."""
    if not isinstance(text, str):
        return text
    out = SECRET_SK_RE.sub("<redacted>", text)
    out = BEARER_RE.sub("Bearer <redacted>", out)
    out = SECRET_EM_RE.sub("<redacted>", out)
    if token and len(token) >= 4:
        out = out.replace(token, "<redacted>")
    terms = sorted(
        {term for term in redact_terms if isinstance(term, str) and term},
        key=len,
        reverse=True,
    )
    for term in terms:
        out = out.replace(term, "<redacted>")
    return out


def scrub_obj(
    value: Any,
    redact_terms: Sequence[str] = (),
    token: str | None = None,
) -> Any:
    if isinstance(value, dict):
        out: dict[str, Any] = {}
        for key, item in value.items():
            new_key = scrub_text(key, redact_terms, token) if isinstance(key, str) else key
            out[new_key] = scrub_obj(item, redact_terms, token)
        return out
    if isinstance(value, (list, tuple)):
        return [scrub_obj(item, redact_terms, token) for item in value]
    if isinstance(value, str):
        return scrub_text(value, redact_terms, token)
    return value


def process_text(
    text: Any,
    strip_fences: bool = False,
    redact_terms: Sequence[str] = (),
    token: str | None = None,
) -> str:
    if not isinstance(text, str):
        return ""
    out = strip_code_fences(text) if strip_fences else text
    out = scrub_text(out, redact_terms, token)
    return out.strip()


def derive_title(text: str, limit: int = 120) -> str:
    for line in (text or "").splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        stripped = re.sub(r"^#{1,6}\s+", "", stripped)
        stripped = re.sub(r"^[-*+]\s+", "", stripped)
        return truncate(stripped.strip(), limit)
    return ""


def extract_markdown_steps(content: str) -> list[str]:
    steps: list[str] = []
    for line in (content or "").splitlines():
        match = CHECKBOX_RE.match(line) or BULLET_RE.match(line)
        if not match:
            continue
        step = match.group(1).strip()
        if step:
            steps.append(truncate(step, 500))
            if len(steps) >= 20:
                break
    return steps


# ---------------------------------------------------------------------------
# URL and proxy handling
# ---------------------------------------------------------------------------


def normalize_url(raw: str | None) -> tuple[str, str, str]:
    """Return (base_url, mcp_url, hostname) with trailing /, /mcp, /v1 removed."""
    value = (raw or DEFAULT_URL).strip() or DEFAULT_URL
    if "://" not in value:
        value = "http://" + value
    parts = urllib.parse.urlsplit(value)
    if parts.scheme not in {"http", "https"}:
        raise CliError(f"Unsupported URL scheme: {parts.scheme!r}")
    if parts.username is not None or parts.password is not None:
        raise CliError("URL must not contain embedded credentials")
    if not parts.hostname:
        raise CliError("URL must include a hostname")
    path = (parts.path or "").rstrip("/")
    changed = True
    while changed:
        changed = False
        if path == "/mcp" or path.endswith("/mcp"):
            path = path[:-4].rstrip("/")
            changed = True
        elif path == "/v1" or path.endswith("/v1"):
            path = path[:-3].rstrip("/")
            changed = True
    if path == "/":
        path = ""
    base = urllib.parse.urlunsplit((parts.scheme, parts.netloc, path, "", "")).rstrip("/")
    mcp = base + "/mcp"
    return base, mcp, parts.hostname


def is_local_or_private_host(host: str | None) -> bool:
    if not host:
        return False
    value = host.strip().lower().strip("[]")
    if value == "localhost" or value.endswith(".localhost"):
        return True
    try:
        address = ipaddress.ip_address(value)
    except ValueError:
        return False
    return bool(address.is_loopback or address.is_private)


def should_bypass_proxy(host: str | None, no_proxy_flag: bool = False) -> bool:
    return bool(
        no_proxy_flag
        or env_flag("EXPERIENCE_MEMORY_NO_PROXY")
        or is_local_or_private_host(host)
    )


def build_opener(host: str | None, no_proxy_flag: bool = False) -> urllib.request.OpenerDirector:
    if should_bypass_proxy(host, no_proxy_flag):
        return urllib.request.build_opener(urllib.request.ProxyHandler({}))
    return urllib.request.build_opener()


# ---------------------------------------------------------------------------
# Strict AddItemInput validation (mirrors the service's additionalProperties:false)
# ---------------------------------------------------------------------------


def _check_optional_str(obj: dict[str, Any], key: str, limit: int) -> None:
    if key not in obj or obj[key] is None:
        return
    value = obj[key]
    if not isinstance(value, str) or len(value) > limit:
        raise ValueError(f"{key} must be a string of at most {limit} characters")


def _check_scope(scope: Any) -> None:
    if scope is None:
        return
    if not isinstance(scope, dict):
        raise ValueError("scope must be an object")
    extra = set(scope) - SCOPE_KEYS
    if extra:
        raise ValueError(f"scope has unexpected keys: {sorted(extra)}")
    for key, value in scope.items():
        if value is not None and not isinstance(value, str):
            raise ValueError(f"scope.{key} must be a string or null")


def _check_tool(tool: Any) -> None:
    if tool is None:
        return
    if not isinstance(tool, dict):
        raise ValueError("tool must be an object")
    extra = set(tool) - TOOL_KEYS
    if extra:
        raise ValueError(f"tool has unexpected keys: {sorted(extra)}")
    name = tool.get("name")
    if not isinstance(name, str) or not (1 <= len(name) <= 120):
        raise ValueError("tool.name must be a string of 1..120 characters")
    _check_optional_str(tool, "operation", 80)
    _check_optional_str(tool, "version", 40)


def _check_evidence(evidence: Any) -> None:
    if evidence is None:
        return
    if not isinstance(evidence, dict):
        raise ValueError("evidence must be an object")
    extra = set(evidence) - EVIDENCE_KEYS
    if extra:
        raise ValueError(f"evidence has unexpected keys: {sorted(extra)}")
    for key, value in evidence.items():
        if not isinstance(value, list) or len(value) > 20:
            raise ValueError(f"evidence.{key} must be a list of at most 20 strings")
        if not all(isinstance(item, str) for item in value):
            raise ValueError(f"evidence.{key} must contain only strings")


def validate_add_item(item: Any) -> bool:
    """Raise ValueError unless item is a valid AddItemInput per the service schema."""
    if not isinstance(item, dict):
        raise ValueError("item must be an object")
    extra = set(item) - ALLOWED_TOP_LEVEL
    if extra:
        raise ValueError(f"unexpected top-level keys: {sorted(extra)}")
    for required in ("content", "experience_type", "task_type"):
        if required not in item:
            raise ValueError(f"missing required key: {required}")

    content = item["content"]
    if not isinstance(content, str) or not (1 <= len(content) <= 8000):
        raise ValueError("content must be a string of 1..8000 characters")
    experience_type = item["experience_type"]
    if experience_type not in EXPERIENCE_TYPES:
        raise ValueError(f"invalid experience_type: {experience_type!r}")
    task_type = item["task_type"]
    if (
        not isinstance(task_type, str)
        or not (3 <= len(task_type) <= 64)
        or not TASK_TYPE_RE.match(task_type)
    ):
        raise ValueError(f"invalid task_type: {task_type!r}")

    if "task_type_confidence" in item:
        value = item["task_type_confidence"]
        if not is_number(value) or not (0.0 <= float(value) <= 1.0):
            raise ValueError("task_type_confidence must be a number in [0, 1]")
    if "task_type_source" in item and item["task_type_source"] is not None:
        if item["task_type_source"] not in TASK_TYPE_SOURCES:
            raise ValueError(f"invalid task_type_source: {item['task_type_source']!r}")
    _check_optional_str(item, "title", 120)
    _check_scope(item.get("scope"))
    if "granularity" in item and item["granularity"] not in GRANULARITIES:
        raise ValueError(f"invalid granularity: {item['granularity']!r}")
    _check_tool(item.get("tool"))
    _check_optional_str(item, "step_ref", 120)

    if "tags" in item:
        tags = item["tags"]
        if not isinstance(tags, list) or len(tags) > 16:
            raise ValueError("tags must be a list of at most 16 strings")
        if not all(isinstance(tag, str) and len(tag) <= 32 for tag in tags):
            raise ValueError("tags must be strings of at most 32 characters")

    _check_optional_str(item, "trigger", 500)
    if "steps" in item:
        steps = item["steps"]
        if not isinstance(steps, list) or len(steps) > 20:
            raise ValueError("steps must be a list of at most 20 strings")
        if not all(isinstance(step, str) and len(step) <= 500 for step in steps):
            raise ValueError("steps must be strings of at most 500 characters")
    _check_optional_str(item, "error_signature", 300)
    _check_optional_str(item, "resolution", 2000)
    _check_evidence(item.get("evidence"))

    if "confidence" in item:
        value = item["confidence"]
        if not is_number(value) or not (0.0 <= float(value) <= 1.0):
            raise ValueError("confidence must be a number in [0, 1]")
    if "verified" in item and not isinstance(item["verified"], bool):
        raise ValueError("verified must be a boolean")

    if "source" in item and item["source"] is not None:
        source = item["source"]
        if not isinstance(source, dict):
            raise ValueError("source must be an object")
        extra = set(source) - SOURCE_KEYS
        if extra:
            raise ValueError(f"source has unexpected keys: {sorted(extra)}")
        if "kind" in source and source["kind"] not in SOURCE_KINDS:
            raise ValueError(f"invalid source.kind: {source['kind']!r}")
        if "ref" in source and source["ref"] is not None and not isinstance(source["ref"], str):
            raise ValueError("source.ref must be a string or null")

    if "expires_at" in item and item["expires_at"] is not None:
        if not isinstance(item["expires_at"], str):
            raise ValueError("expires_at must be a string or null")
    if "metadata" in item and item["metadata"] is not None:
        metadata = item["metadata"]
        if not isinstance(metadata, dict):
            raise ValueError("metadata must be an object or null")
        if len(metadata) > 32:
            raise ValueError("metadata must have at most 32 keys")
    if "infer" in item and not isinstance(item["infer"], bool):
        raise ValueError("infer must be a boolean")
    if "dedupe" in item and item["dedupe"] not in DEDUPE_VALUES:
        raise ValueError(f"invalid dedupe: {item['dedupe']!r}")
    if "client_request_id" in item and item["client_request_id"] is not None:
        value = item["client_request_id"]
        if not isinstance(value, str) or len(value) > 128:
            raise ValueError("client_request_id must be a string of at most 128 characters")

    # Write Playbook requirements.
    if experience_type == "pitfall":
        if not all(first_nonempty_str(item.get(k)) for k in ("trigger", "error_signature", "resolution")):
            raise ValueError("pitfall requires trigger, error_signature and resolution")
    elif experience_type == "procedure":
        if not item.get("steps"):
            raise ValueError("procedure requires non-empty steps")
    elif experience_type == "decision":
        if not all(first_nonempty_str(item.get(k)) for k in ("trigger", "resolution")):
            raise ValueError("decision requires trigger and resolution")
    elif experience_type == "fact":
        if not item.get("tags"):
            raise ValueError("fact requires non-empty tags")
    elif experience_type == "result":
        evidence = item.get("evidence")
        if not isinstance(evidence, dict) or not any(evidence.get(k) for k in EVIDENCE_KEYS):
            raise ValueError("result requires non-empty EvidenceInput")

    if item.get("granularity") == "tool_call" and not item.get("tool"):
        raise ValueError("granularity=tool_call requires tool")
    return True


# ---------------------------------------------------------------------------
# Record conversion
# ---------------------------------------------------------------------------


def normalize_task_type(raw: Any) -> str | None:
    if not isinstance(raw, str):
        return None
    value = raw.strip().lower()
    if not value:
        return None
    value = re.sub(r"[/:\s\\]+", ".", value)
    value = re.sub(r"[^a-z0-9._-]+", "", value)
    value = re.sub(r"\.+", ".", value).strip(".")
    if 3 <= len(value) <= 64 and TASK_TYPE_RE.match(value):
        return value
    return None


def _is_hb_evidence_list(value: Any) -> bool:
    if isinstance(value, dict):
        return any(k in value for k in ("experiment", "record", "hash"))
    if isinstance(value, list) and value:
        if not all(isinstance(item, dict) for item in value):
            return False
        return any(k in item for item in value for k in ("experiment", "record", "hash"))
    return False


def _sanitize_tool(raw: Any, strip_fences: bool, redact_terms: Sequence[str], token: str | None) -> dict[str, Any] | None:
    if not isinstance(raw, dict):
        return None
    if set(raw) - TOOL_KEYS:
        return None
    name = raw.get("name")
    if not isinstance(name, str):
        return None
    name = truncate(process_text(name, strip_fences, redact_terms, token), 120)
    if not name:
        return None
    out: dict[str, Any] = {"name": name}
    for key, limit in (("operation", 80), ("version", 40)):
        if key not in raw or raw[key] is None:
            continue
        if not isinstance(raw[key], str):
            return None
        value = truncate(process_text(raw[key], strip_fences, redact_terms, token), limit)
        if value:
            out[key] = value
    return out


def _sanitize_steps(raw: Any, strip_fences: bool, redact_terms: Sequence[str], token: str | None) -> list[str]:
    if not isinstance(raw, list):
        return []
    steps: list[str] = []
    for entry in raw:
        if not isinstance(entry, str):
            continue
        value = truncate(process_text(entry, strip_fences, redact_terms, token), 500)
        if value:
            steps.append(value)
        if len(steps) >= 20:
            break
    return steps


def _sanitize_tags(raw: Any, strip_fences: bool, redact_terms: Sequence[str], token: str | None) -> list[str]:
    if not isinstance(raw, list):
        return []
    tags: list[str] = []
    seen: set[str] = set()
    for entry in raw:
        if not isinstance(entry, str):
            continue
        value = truncate(process_text(entry, strip_fences, redact_terms, token), 32)
        if value and value not in seen:
            seen.add(value)
            tags.append(value)
        if len(tags) >= 16:
            break
    return tags


def _sanitize_evidence(raw: Any, strip_fences: bool, redact_terms: Sequence[str], token: str | None) -> dict[str, list[str]] | None:
    if not isinstance(raw, dict):
        return None
    if set(raw) - EVIDENCE_KEYS:
        return None
    out: dict[str, list[str]] = {}
    for key, value in raw.items():
        if not isinstance(value, list):
            return None
        if not all(isinstance(entry, str) for entry in value):
            return None
        cleaned = [
            process_text(entry, strip_fences, redact_terms, token)
            for entry in value
            if process_text(entry, strip_fences, redact_terms, token)
        ]
        if cleaned:
            out[key] = cleaned[:20]
    return out or None


def make_client_request_id(base_id: str, item: dict[str, Any]) -> str:
    safe = re.sub(r"[^A-Za-z0-9._-]+", "-", base_id or "record").strip("-._") or "record"
    key_fields = {
        k: item.get(k)
        for k in (
            "content",
            "experience_type",
            "task_type",
            "title",
            "trigger",
            "error_signature",
            "resolution",
            "steps",
            "tags",
            "scope",
            "source",
        )
        if item.get(k) is not None
    }
    canonical = json.dumps(key_fields, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False)
    digest = hashlib.sha256(canonical.encode("utf-8")).hexdigest()[:12]
    max_base = 128 - 1 - len(digest)
    return f"{safe[:max_base]}-{digest}"


def convert_record(
    record: dict[str, Any],
    *,
    default_ref: str,
    cli_task_type: str | None = None,
    project_id: str | None = None,
    agent_id: str | None = None,
    run_id: str | None = None,
    user_id: str | None = None,
    dedupe: str = "semantic",
    strip_fences: bool = False,
    redact_terms: Sequence[str] = (),
    token: str | None = None,
) -> dict[str, Any]:
    """Convert one HB L0 record or pre-formatted item into a strict AddItemInput."""
    if not isinstance(record, dict):
        raise RecordSkipped("record is not a JSON object")

    def text_field(key: str) -> str:
        value = record.get(key)
        return value.strip() if isinstance(value, str) else ""

    raw_record_id = first_nonempty_str(record.get("record_id"), record.get("id"), record.get("memory_id"))
    raw_meta = record.get("metadata") if isinstance(record.get("metadata"), dict) else {}
    default_ref = (default_ref or "record").strip() or "record"
    source_ref = raw_record_id or default_ref

    content_raw = first_nonempty_str(
        record.get("content"),
        record.get("statement"),
        record.get("text"),
        record.get("summary"),
        record.get("note"),
        record.get("body"),
        record.get("description"),
    )
    if not content_raw:
        fallback_parts = [text_field("error_signature"), text_field("resolution")]
        fallback_parts = [part for part in fallback_parts if part]
        if fallback_parts:
            content_raw = " - ".join(fallback_parts)
        elif text_field("title"):
            content_raw = text_field("title")
        else:
            raise RecordSkipped("missing content")

    content = truncate(process_text(content_raw, strip_fences, redact_terms, token), 8000)
    if not content:
        raise RecordSkipped("content is empty after processing")

    title_raw = text_field("title") or derive_title(content_raw)
    title = truncate(process_text(title_raw, strip_fences, redact_terms, token), 120)

    # task_type: record first valid entry -> explicit CLI --task-type -> misc.general
    task_type: str | None = None
    raw_task_type = record.get("task_type")
    if isinstance(raw_task_type, str):
        task_type = normalize_task_type(raw_task_type)
    elif isinstance(raw_task_type, list):
        for entry in raw_task_type:
            candidate = normalize_task_type(entry)
            if candidate:
                task_type = candidate
                break
    if task_type:
        explicit_task_type = True
    elif cli_task_type:
        task_type = cli_task_type
        explicit_task_type = True
    else:
        task_type = DEFAULT_TASK_TYPE
        explicit_task_type = False
    task_type_source = "explicit" if explicit_task_type else "import"
    task_type_confidence = 0.9 if explicit_task_type else 0.3

    experience_type = text_field("experience_type").lower()
    if experience_type not in EXPERIENCE_TYPES:
        experience_type = "note"

    trigger = truncate(process_text(text_field("trigger"), strip_fences, redact_terms, token), 500)
    error_signature = truncate(process_text(text_field("error_signature"), strip_fences, redact_terms, token), 300)
    resolution = truncate(process_text(text_field("resolution"), strip_fences, redact_terms, token), 2000)
    step_ref = truncate(process_text(text_field("step_ref"), strip_fences, redact_terms, token), 120)
    expires_at = process_text(text_field("expires_at"), strip_fences, redact_terms, token)

    raw_granularity = text_field("granularity").lower()
    granularity = raw_granularity if raw_granularity in GRANULARITIES else "task"
    tool = _sanitize_tool(record.get("tool"), strip_fences, redact_terms, token)
    if granularity == "tool_call" and tool is None:
        granularity = "task"

    steps = _sanitize_steps(record.get("steps"), strip_fences, redact_terms, token)
    tags = _sanitize_tags(record.get("tags"), strip_fences, redact_terms, token)

    raw_evidence = record.get("evidence")
    hb_evidence: Any = None
    evidence: dict[str, list[str]] | None = None
    if _is_hb_evidence_list(raw_evidence):
        hb_evidence = [raw_evidence] if isinstance(raw_evidence, dict) else raw_evidence
    else:
        evidence = _sanitize_evidence(raw_evidence, strip_fences, redact_terms, token)

    # Write Playbook enforcement: downgrade rather than let the server return 400.
    if experience_type == "pitfall" and not (trigger and error_signature and resolution):
        experience_type = "note"
    elif experience_type == "procedure":
        if not steps:
            steps = extract_markdown_steps(content)
        if not steps:
            experience_type = "note"
    elif experience_type == "decision" and not (trigger and resolution):
        experience_type = "note"
    elif experience_type == "fact" and not tags:
        tags = [task_type.split(".")[0]]
    elif experience_type == "result" and evidence is None:
        experience_type = "note"

    raw_confidence = record.get("confidence")
    confidence = float(raw_confidence) if is_number(raw_confidence) and 0.0 <= float(raw_confidence) <= 1.0 else 0.6
    verified = record.get("verified") if isinstance(record.get("verified"), bool) else False

    raw_scope = record.get("scope") if isinstance(record.get("scope"), dict) else {}

    def scope_value(*candidates: Any) -> str:
        value = first_nonempty_str(*candidates)
        return process_text(value, strip_fences, redact_terms, token) if value else ""

    rec_project = record.get("project")
    if isinstance(rec_project, str) and rec_project.strip() == "scenario":
        rec_project = None

    scope: dict[str, str] = {}
    for key, value in (
        ("project_id", scope_value(project_id, raw_scope.get("project_id"), rec_project)),
        ("agent_id", scope_value(agent_id, raw_scope.get("agent_id"))),
        ("run_id", scope_value(run_id, raw_scope.get("run_id"), record.get("run_id"))),
        ("user_id", scope_value(user_id, raw_scope.get("user_id"))),
    ):
        if value:
            scope[key] = value

    scrubbed_ref = process_text(source_ref, strip_fences, redact_terms, token) or "record"
    source = {"kind": "import", "ref": scrubbed_ref}

    # Move HB provenance into metadata.
    metadata: dict[str, Any] = dict(raw_meta)
    hb_meta: dict[str, Any] = {}
    hb_record_id = first_nonempty_str(record.get("record_id"), raw_meta.get("hb_record_id"), default_ref)
    if hb_record_id:
        hb_meta["hb_record_id"] = hb_record_id
    if text_field("source_experiment"):
        hb_meta["hb_source_experiment"] = text_field("source_experiment")
    if text_field("created_at"):
        hb_meta["hb_created_at"] = text_field("created_at")
    if "applies_when" in record and record.get("applies_when") not in (None, "", [], {}):
        hb_meta["hb_applies_when"] = record.get("applies_when")
    if hb_evidence is not None:
        hb_meta["hb_evidence"] = hb_evidence
    metadata.update(hb_meta)
    metadata = scrub_obj(metadata, redact_terms, token)
    if len(metadata) > 32:
        hb_keys = [key for key in metadata if key in hb_meta]
        other_keys = [key for key in metadata if key not in hb_meta]
        kept = {key: metadata[key] for key in hb_keys[:32]}
        for key in other_keys:
            if len(kept) >= 32:
                break
            kept[key] = metadata[key]
        metadata = kept

    item: dict[str, Any] = {
        "content": content,
        "experience_type": experience_type,
        "task_type": task_type,
        "task_type_confidence": task_type_confidence,
        "task_type_source": task_type_source,
    }
    if title:
        item["title"] = title
    if scope:
        item["scope"] = scope
    item["granularity"] = granularity
    if tool is not None:
        item["tool"] = tool
    if step_ref:
        item["step_ref"] = step_ref
    if tags:
        item["tags"] = tags
    if trigger:
        item["trigger"] = trigger
    if steps:
        item["steps"] = steps
    if error_signature:
        item["error_signature"] = error_signature
    if resolution:
        item["resolution"] = resolution
    if evidence is not None:
        item["evidence"] = evidence
    item["confidence"] = confidence
    item["verified"] = verified
    item["source"] = source
    if expires_at:
        item["expires_at"] = expires_at
    if metadata:
        item["metadata"] = metadata
    item["infer"] = False
    item["dedupe"] = dedupe
    item["client_request_id"] = make_client_request_id(scrubbed_ref, item)

    try:
        validate_add_item(item)
    except ValueError as exc:
        raise RecordSkipped(f"converted item failed schema validation: {exc}") from None
    return item


# ---------------------------------------------------------------------------
# Source loading
# ---------------------------------------------------------------------------


def _read_text_file(path: Path) -> str:
    try:
        return path.read_text(encoding="utf-8-sig")
    except UnicodeDecodeError as exc:
        raise CliError(f"{path}: not valid UTF-8 ({exc})") from None
    except OSError as exc:
        raise CliError(f"{path}: {exc}") from None


def _load_jsonl_records(path: Path) -> list[tuple[dict[str, Any], str, str]]:
    text = _read_text_file(path)
    records: list[tuple[dict[str, Any], str, str]] = []
    for line_no, line in enumerate(text.splitlines(), start=1):
        if not line.strip():
            continue
        try:
            value = strict_json_loads(line)
        except (json.JSONDecodeError, ValueError) as exc:
            raise CliError(f"{path}:{line_no}: invalid JSON: {exc}") from None
        if not isinstance(value, dict):
            raise CliError(f"{path}:{line_no}: JSONL record must be an object")
        records.append((value, f"{path.stem}-{line_no}", f"{path.name}:{line_no}"))
    return records


def _load_json_records(path: Path) -> list[tuple[dict[str, Any], str, str]]:
    text = _read_text_file(path)
    try:
        value = strict_json_loads(text)
    except (json.JSONDecodeError, ValueError) as exc:
        raise CliError(f"{path}: invalid JSON: {exc}") from None
    if isinstance(value, dict):
        return [(value, path.stem, path.name)]
    if isinstance(value, list) and all(isinstance(entry, dict) for entry in value):
        return [
            (entry, f"{path.stem}-{idx}", f"{path.name}[{idx}]")
            for idx, entry in enumerate(value, start=1)
        ]
    raise CliError(f"{path}: JSON source must be an object or a list of objects")


def _note_record(path: Path, text: str, record_id: str) -> dict[str, Any]:
    return {
        "record_id": record_id,
        "content": text,
        "title": derive_title(text),
        "experience_type": "note",
    }


def _load_note_directory(directory: Path) -> list[tuple[dict[str, Any], str, str]]:
    paths: list[Path] = []
    for root, dirs, files in os.walk(directory, followlinks=False):
        dirs[:] = sorted(name for name in dirs if not (Path(root) / name).is_symlink())
        for name in sorted(files):
            path = Path(root) / name
            if path.suffix.lower() not in {".md", ".txt"}:
                continue
            if path.is_symlink() or not path.is_file():
                continue
            paths.append(path)
    paths.sort(key=lambda p: p.relative_to(directory).as_posix())
    if not paths:
        raise CliError(f"No records.jsonl or .md/.txt note files found in {directory}")

    records: list[tuple[dict[str, Any], str, str]] = []
    seen_stems: dict[str, int] = {}
    for path in paths:
        text = _read_text_file(path)
        if not text.strip():
            continue
        rel = path.relative_to(directory).as_posix()
        stem = path.stem
        count = seen_stems.get(stem, 0) + 1
        seen_stems[stem] = count
        record_id = stem if count == 1 else f"{stem}-{count}"
        records.append((_note_record(path, text, record_id), record_id, rel))
    return records


def load_source_records(source: Path) -> list[tuple[dict[str, Any], str, str]]:
    if not source.exists():
        raise CliError(f"Source not found: {source}")
    if source.is_dir():
        records_file = source / "records.jsonl"
        if records_file.is_file():
            return _load_jsonl_records(records_file)
        return _load_note_directory(source)
    if source.is_file():
        suffix = source.suffix.lower()
        if suffix == ".jsonl":
            return _load_jsonl_records(source)
        if suffix == ".json":
            return _load_json_records(source)
        if suffix in {".md", ".txt"}:
            text = _read_text_file(source)
            if not text.strip():
                return []
            return [(_note_record(source, text, source.stem), source.stem, source.name)]
        raise CliError(f"Unsupported source file type: {source}")
    raise CliError(f"Source must be a directory or regular file: {source}")


def write_jsonl_atomic(path: Path, items: Sequence[dict[str, Any]]) -> None:
    if path.is_symlink():
        raise CliError(f"Refusing to write through symbolic link: {path}")
    if path.exists() and path.is_dir():
        raise CliError(f"--out path is a directory: {path}")
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        raise CliError(f"Cannot create parent directory for {path}: {exc}") from None
    tmp_name = None
    try:
        fd, tmp_name = tempfile.mkstemp(prefix=".experience-out-", dir=str(path.parent))
        os.chmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as handle:
            for item in items:
                handle.write(
                    json.dumps(item, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False)
                )
                handle.write("\n")
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(tmp_name, path)
        tmp_name = None
    except (OSError, ValueError) as exc:
        raise CliError(f"Cannot write {path}: {exc}") from None
    finally:
        if tmp_name:
            try:
                os.unlink(tmp_name)
            except OSError:
                pass


# ---------------------------------------------------------------------------
# HTTP / MCP client
# ---------------------------------------------------------------------------


class MemoryClient:
    def __init__(
        self,
        url: str | None,
        *,
        token: str | None = None,
        no_proxy: bool = False,
        timeout: float = 30.0,
    ) -> None:
        self.base_url, self.mcp_url, self.hostname = normalize_url(url)
        self.token = token or None
        self.timeout = timeout
        self.bypass_proxy = should_bypass_proxy(self.hostname, no_proxy)
        self.opener = build_opener(self.hostname, no_proxy)

    def scrub(self, value: Any) -> Any:
        return scrub_text(value, (), self.token)

    def _headers(self, *, json_body: bool = False, mcp: bool = False) -> dict[str, str]:
        headers = {
            "Accept": "application/json, text/event-stream" if mcp else "application/json",
            "User-Agent": "hb-experience-memory-connector/1.0",
        }
        if json_body:
            headers["Content-Type"] = "application/json"
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        return headers

    def _request_raw(
        self,
        method: str,
        url: str,
        payload: Any = None,
        *,
        mcp: bool = False,
    ) -> tuple[int, str, bytes, dict[str, str]]:
        data = None
        if payload is not None:
            try:
                data = json.dumps(payload, ensure_ascii=False, allow_nan=False).encode("utf-8")
            except (TypeError, ValueError) as exc:
                raise ConnectorError(f"Invalid JSON payload: {exc}") from None
        request = urllib.request.Request(
            url,
            data=data,
            method=method,
            headers=self._headers(json_body=payload is not None, mcp=mcp),
        )
        try:
            with self.opener.open(request, timeout=self.timeout) as response:
                raw = response.read()
                headers = {key: value for key, value in response.headers.items()}
                return response.status, response.headers.get("Content-Type", ""), raw, headers
        except urllib.error.HTTPError as exc:
            raw = exc.read() if exc.fp else b""
            headers = {key: value for key, value in exc.headers.items()} if exc.headers else {}
            ctype = exc.headers.get("Content-Type", "") if exc.headers else ""
            raise self._http_error(exc.code, raw, ctype, headers, method, url) from None
        except urllib.error.URLError as exc:
            reason = exc.reason
            if isinstance(reason, (TimeoutError, socket.timeout)):
                raise ConnectorError(f"Request to {url} timed out") from None
            raise ConnectorError(f"Request to {url} failed: {self.scrub(reason)}") from None
        except (TimeoutError, socket.timeout):
            raise ConnectorError(f"Request to {url} timed out") from None

    def _http_error(
        self,
        status: int,
        raw: bytes,
        ctype: str,
        headers: dict[str, str],
        method: str,
        url: str,
    ) -> ConnectorError:
        text = raw.decode("utf-8", errors="replace") if raw else ""
        parsed: Any = None
        if text.strip():
            try:
                parsed = strict_json_loads(text)
            except (json.JSONDecodeError, ValueError):
                parsed = None
        code = None
        message = None
        details = None
        request_id = None
        retryable = None
        if isinstance(parsed, dict):
            code = parsed.get("code")
            message = parsed.get("message")
            details = parsed.get("details")
            request_id = parsed.get("request_id")
            retryable = parsed.get("retryable")
        if not request_id:
            for key, value in headers.items():
                if key.lower() == "x-request-id":
                    request_id = value
                    break
        if not isinstance(message, str) or not message.strip():
            snippet = text.strip()[:500]
            message = f"HTTP {status} from {url}" + (f": {snippet}" if snippet else "")
        else:
            prefix = f"{code}: " if code else ""
            message = f"HTTP {status} {prefix}{message}"
        return ConnectorError(
            self.scrub(message),
            status=status,
            code=str(code) if code is not None else None,
            details=scrub_obj(details, (), self.token) if details is not None else None,
            request_id=str(request_id) if request_id is not None else None,
            retryable=retryable if isinstance(retryable, bool) else None,
        )

    def request_json(self, method: str, path: str, payload: Any = None) -> Any:
        url = self.base_url + path
        status, _ctype, raw, _headers = self._request_raw(method, url, payload)
        text = raw.decode("utf-8", errors="replace") if raw else ""
        if not text.strip():
            return {}
        try:
            return strict_json_loads(text)
        except (json.JSONDecodeError, ValueError) as exc:
            raise ConnectorError(
                f"Invalid JSON response from {url} (HTTP {status}): {self.scrub(exc)}",
                status=status,
            ) from None

    def get_health(self) -> Any:
        return self.request_json("GET", "/v1/health")

    def post_rest_or_mcp(
        self,
        path: str,
        payload: Any,
        mcp_tool: str,
        mcp_arguments: Any | None = None,
    ) -> tuple[Any, str]:
        try:
            return self.request_json("POST", path, payload), "rest"
        except ConnectorError as exc:
            if exc.status != 404:
                raise
            return self.mcp_call(mcp_tool, mcp_arguments if mcp_arguments is not None else payload), "mcp"

    def mcp_call(self, tool_name: str, arguments: dict[str, Any]) -> Any:
        request = {
            "jsonrpc": "2.0",
            "id": 1,
            "method": "tools/call",
            "params": {"name": tool_name, "arguments": arguments},
        }
        status, ctype, raw, _headers = self._request_raw("POST", self.mcp_url, request, mcp=True)
        text = raw.decode("utf-8", errors="replace") if raw else ""
        message = self._parse_mcp_message(text, ctype, status)
        if message.get("error") is not None:
            error = message["error"]
            if isinstance(error, dict):
                code = error.get("code")
                text_msg = error.get("message") or "MCP error"
                details = error.get("data")
                raise ConnectorError(
                    f"MCP error {code}: {self.scrub(text_msg)}",
                    code=str(code) if code is not None else None,
                    details=scrub_obj(details, (), self.token) if details is not None else None,
                )
            raise ConnectorError(f"MCP error: {self.scrub(error)}")
        return self._unwrap_mcp_result(message.get("result"))

    def _parse_mcp_message(self, text: str, ctype: str, status: int) -> dict[str, Any]:
        stripped = text.lstrip()
        message: Any = None
        if (
            "text/event-stream" in (ctype or "").lower()
            or stripped.startswith("event:")
            or stripped.startswith("data:")
        ):
            payloads: list[Any] = []
            for line in text.splitlines():
                line = line.strip()
                if not line.startswith("data:"):
                    continue
                data = line[5:].strip()
                if not data or data == "[DONE]":
                    continue
                try:
                    payloads.append(strict_json_loads(data))
                except (json.JSONDecodeError, ValueError):
                    continue
            for payload in reversed(payloads):
                if isinstance(payload, dict) and ("result" in payload or "error" in payload):
                    message = payload
                    break
            if message is None and payloads:
                message = payloads[-1]
            if message is None:
                raise ConnectorError(f"Empty SSE response from {self.mcp_url}", status=status)
        else:
            if not stripped:
                raise ConnectorError(f"Empty response from {self.mcp_url}", status=status)
            try:
                message = strict_json_loads(text)
            except (json.JSONDecodeError, ValueError) as exc:
                raise ConnectorError(
                    f"Invalid JSON-RPC response from {self.mcp_url}: {self.scrub(exc)}",
                    status=status,
                ) from None
        if not isinstance(message, dict):
            raise ConnectorError(f"Invalid JSON-RPC response from {self.mcp_url}", status=status)
        return message

    def _unwrap_mcp_result(self, result: Any) -> Any:
        if result is None:
            return {}
        if not isinstance(result, dict):
            return result
        texts: list[str] = []
        content = result.get("content")
        if isinstance(content, list):
            for part in content:
                if isinstance(part, dict) and part.get("type") == "text" and isinstance(part.get("text"), str):
                    texts.append(part["text"])
        if result.get("isError") is True:
            raise ConnectorError(self.scrub("\n".join(texts).strip() or "MCP tool returned an error"))
        structured = result.get("structuredContent")
        if isinstance(structured, (dict, list)):
            return structured
        if texts:
            joined = "\n".join(texts).strip()
            try:
                parsed = strict_json_loads(joined)
                if isinstance(parsed, (dict, list)):
                    return parsed
            except (json.JSONDecodeError, ValueError):
                pass
            for text in texts:
                try:
                    parsed = strict_json_loads(text)
                    if isinstance(parsed, (dict, list)):
                        return parsed
                except (json.JSONDecodeError, ValueError):
                    continue
            return {"text": joined}
        return result


# ---------------------------------------------------------------------------
# Context pack handling and neutral NOTES.md rendering
# ---------------------------------------------------------------------------


@dataclass
class PackItem:
    id: str
    generated_id: bool
    section: str
    target_kind: str
    type: str
    data: dict[str, Any]


def unwrap_pack(response: Any) -> Any:
    if isinstance(response, list):
        return {"items": response}
    if not isinstance(response, dict):
        return response
    marker_keys = ("sections", "items", "strong", "weak", "text", "results")
    for key in ("pack", "bundle", "data"):
        inner = response.get(key)
        if isinstance(inner, dict) and not any(k in response for k in marker_keys):
            merged = dict(inner)
            for extra_key, extra_value in response.items():
                if extra_key != key and extra_key not in merged:
                    merged[extra_key] = extra_value
            return merged
    return response


def _unwrap_pack_entry(entry: Any) -> tuple[str | None, dict[str, Any]]:
    wrapper_kind: str | None = None
    if isinstance(entry, str):
        return None, {"content": entry}
    if not isinstance(entry, dict):
        try:
            text = json.dumps(entry, ensure_ascii=False, sort_keys=True)
        except (TypeError, ValueError):
            text = str(entry)
        return None, {"content": text}
    data = dict(entry)
    for subkey in ("memory", "principle", "case"):
        sub = entry.get(subkey)
        if isinstance(sub, dict) and sub:
            wrapper_kind = subkey
            merged = {k: v for k, v in entry.items() if k != subkey}
            merged.update(sub)
            data = merged
            break
    return wrapper_kind, data


def _entry_has_body(data: dict[str, Any]) -> bool:
    for key in ("content", "statement", "text", "summary", "title", "resolution"):
        value = data.get(key)
        if isinstance(value, str) and value.strip():
            return True
    for list_key in ("steps", "key_flow", "pillars"):
        value = data.get(list_key)
        if isinstance(value, list) and any(str(x).strip() for x in value):
            return True
    return False


def _entry_content(data: dict[str, Any]) -> str:
    for key in ("content", "statement", "text", "summary"):
        value = data.get(key)
        if isinstance(value, str) and value.strip():
            return value
    title = data.get("title")
    if isinstance(title, str) and title.strip():
        return title
    try:
        return json.dumps(data, ensure_ascii=False, sort_keys=True)
    except (TypeError, ValueError):
        return str(data)


def hydrate_pack_entries(client: MemoryClient, pack: dict[str, Any]) -> None:
    """Hydrate v1.1.0 citation-only stubs in sections.{strong,weak} with full record bodies."""
    containers: list[list[Any]] = []
    for top_key in ("strong", "constraints", "weak", "reference", "items"):
        val = pack.get(top_key)
        if isinstance(val, list):
            containers.append(val)
    sections = pack.get("sections")
    if isinstance(sections, dict):
        for sec_key in ("strong", "constraints", "weak", "reference", "items"):
            val = sections.get(sec_key)
            if isinstance(val, list):
                containers.append(val)

    for entries in containers:
        for entry in entries:
            if not isinstance(entry, dict):
                continue
            wrapper_kind, unwrapped = _unwrap_pack_entry(entry)
            if _entry_has_body(unwrapped):
                continue
            item_id = ""
            for id_key in ("record_id", "memory_id", "principle_id", "case_id", "target_id", "id"):
                val = unwrapped.get(id_key)
                if isinstance(val, str) and val.strip():
                    item_id = val.strip()
                    break
            if not item_id:
                continue
            raw_kind = wrapper_kind or (unwrapped.get("kind") if isinstance(unwrapped.get("kind"), str) else "")
            if raw_kind == "case" or item_id.startswith("case_"):
                kind = "case"
            elif raw_kind == "principle" or item_id.startswith(("pr_", "prin_")):
                kind = "principle"
            else:
                kind = "memory"

            quoted = urllib.parse.quote(item_id, safe="")
            detail: Any = None
            try:
                if kind == "memory":
                    try:
                        resp = client.request_json("GET", f"/v1/memories/{quoted}")
                    except ConnectorError as exc:
                        if exc.status != 404:
                            raise
                        resp = client.mcp_call("memory_get", {"memory_id": item_id})
                    if isinstance(resp, dict):
                        detail = resp.get("memory") if isinstance(resp.get("memory"), dict) else resp
                elif kind == "case":
                    try:
                        resp = client.request_json("GET", f"/v1/cases/{quoted}")
                    except ConnectorError as exc:
                        if exc.status != 404:
                            raise
                        resp = client.mcp_call("memory_cases", {"case_id": item_id})
                    if isinstance(resp, dict):
                        if isinstance(resp.get("case"), dict):
                            detail = resp["case"]
                        elif isinstance(resp.get("cases"), list) and resp["cases"] and isinstance(resp["cases"][0], dict):
                            detail = resp["cases"][0]
                        elif any(k in resp for k in ("key_flow", "pillars", "outcome", "summary", "content")):
                            detail = resp
                elif kind == "principle":
                    try:
                        resp = client.request_json("GET", f"/v1/principles/{quoted}")
                    except ConnectorError as exc:
                        if exc.status != 404:
                            raise
                        resp = client.mcp_call("memory_principles", {"principle_id": item_id})
                    if isinstance(resp, dict):
                        if isinstance(resp.get("principle"), dict):
                            detail = resp["principle"]
                        elif isinstance(resp.get("principles"), list) and resp["principles"] and isinstance(resp["principles"][0], dict):
                            detail = resp["principles"][0]
                        elif any(k in resp for k in ("statement", "mechanism", "applies_when")):
                            detail = resp
            except ConnectorError:
                continue

            if not isinstance(detail, dict):
                continue
            for k, v in detail.items():
                if k not in entry or entry[k] in (None, "", [], {}):
                    entry[k] = v
            if kind == "case" and not any(
                isinstance(entry.get(k), str) and entry[k].strip()
                for k in ("content", "statement", "text", "summary")
            ):
                parts_c: list[str] = []
                if isinstance(detail.get("outcome"), str) and detail["outcome"].strip():
                    parts_c.append(f"outcome={detail['outcome'].strip()}")
                for lkey in ("pillars", "key_flow"):
                    lval = detail.get(lkey)
                    if isinstance(lval, list) and lval:
                        joined = "; ".join(str(x).strip() for x in lval[:6] if str(x).strip())
                        if joined:
                            parts_c.append(f"{lkey}: {joined}")
                lineage = detail.get("lineage") or detail.get("derived_from")
                if isinstance(lineage, list) and lineage:
                    parts_c.append("derived_from=" + ",".join(str(x) for x in lineage[:8]))
                if parts_c:
                    entry["summary"] = " | ".join(parts_c)


def iter_pack_items(pack: Any) -> list[PackItem]:
    if not isinstance(pack, dict):
        return []
    raw_entries: list[tuple[str, Any]] = []
    for key in ("strong", "constraints", "weak", "reference", "items", "memories", "results"):
        value = pack.get(key)
        if isinstance(value, list):
            raw_entries.extend((key, entry) for entry in value)
    sections = pack.get("sections")
    if isinstance(sections, dict):
        for key in ("strong", "constraints", "weak", "reference", "items"):
            value = sections.get(key)
            if isinstance(value, list):
                raw_entries.extend((key, entry) for entry in value)

    items: list[PackItem] = []
    seen_ids: set[str] = set()
    seen_contents: set[str] = set()
    for section, entry in raw_entries:
        wrapper_kind, data = _unwrap_pack_entry(entry)
        item_id = ""
        for key in ("record_id", "memory_id", "principle_id", "case_id", "target_id", "id"):
            value = data.get(key)
            if isinstance(value, (str, int)) and str(value).strip():
                item_id = str(value).strip()
                break
        content_for_dedupe = _entry_content(data)
        if item_id:
            if item_id in seen_ids:
                continue
            seen_ids.add(item_id)
        else:
            if content_for_dedupe in seen_contents:
                continue
            seen_contents.add(content_for_dedupe)
            item_id = f"item_{len(items) + 1}"

        explicit_kind = data.get("kind") if isinstance(data.get("kind"), str) else None
        if wrapper_kind in TARGET_KINDS:
            target_kind = wrapper_kind
        elif explicit_kind in TARGET_KINDS:
            target_kind = explicit_kind
        elif section in {"strong", "constraints"}:
            target_kind = "principle"
        elif "principle_id" in data or (
            isinstance(data.get("statement"), str)
            and any(key in data for key in ("applies_when", "mechanism", "status"))
        ):
            target_kind = "principle"
        elif "case_id" in data or item_id.startswith("case_"):
            target_kind = "case"
        else:
            target_kind = "memory"

        raw_type = data.get("experience_type") or data.get("type")
        if isinstance(raw_type, str) and raw_type.strip():
            item_type = raw_type.strip()
        elif target_kind in {"principle", "case"}:
            item_type = target_kind
        else:
            item_type = "note"

        items.append(
            PackItem(
                id=item_id,
                generated_id=not bool(item_id) or item_id.startswith("item_") and not any(
                    isinstance(data.get(key), (str, int)) and str(data.get(key)).strip()
                    for key in ("record_id", "memory_id", "principle_id", "case_id", "target_id", "id")
                ),
                section=section,
                target_kind=target_kind,
                type=item_type,
                data=data,
            )
        )
    return items


def extract_search_results(response: Any) -> list[Any]:
    if isinstance(response, list):
        return response
    if isinstance(response, dict):
        for key in ("results", "items", "memories"):
            value = response.get(key)
            if isinstance(value, list):
                return value
        inner = response.get("data")
        if isinstance(inner, (dict, list)):
            return extract_search_results(inner)
    return []


def neutralize_imperatives(text: Any) -> str:
    if not isinstance(text, str):
        return ""
    out = re.sub(r"(?i)\bMUST\s+NOT\b", "previously did not", text)
    out = re.sub(r"(?i)\bMUST[\s_-]+FOLLOW\b", "previously observed", out)
    out = re.sub(r"(?i)\bMUST\b", "previously observed", out)
    out = re.sub(r"(?i)\bConstraints?\b", "Historical observations", out)
    out = re.sub(r"必须\s*遵守", "已观察到", out)
    out = out.replace("必须", "此前观察到")
    return out


def neutralize_headings(text: str) -> str:
    lines: list[str] = []
    for line in (text or "").splitlines():
        match = HEADING_RE.match(line)
        if match:
            title = match.group(3)
            low = title.lower()
            is_sensitive = (
                any(token in low for token in ("constraint", "must", "reference", "strong", "weak", "rule", "instruction"))
                or any(token in title for token in ("必须", "遵守", "约束", "原则", "规则"))
            )
            if is_sensitive:
                if (
                    any(token in low for token in ("constraint", "strong"))
                    or any(token in title for token in ("必须", "遵守", "约束"))
                ):
                    lines.append("## Previously observed items (strong section)")
                elif any(token in low for token in ("reference", "weak")):
                    lines.append("## Previously observed items (reference section)")
                else:
                    lines.append("## Previously observed items")
                continue
        lines.append(line)
    return "\n".join(lines)


def _render_field(label: str, value: Any) -> list[str]:
    text = neutralize_imperatives(str(value)).strip()
    if not text:
        return []
    if "\n" in text:
        return [f"- {label}:"] + [f"  {line}" for line in text.splitlines()]
    return [f"- {label}: {text}"]


def _render_steps(steps: Any) -> list[str]:
    if not isinstance(steps, list) or not steps:
        return []
    lines = ["- Prior steps:"]
    for step in steps:
        text = neutralize_imperatives(str(step)).strip()
        if not text:
            continue
        step_lines = text.splitlines() or [""]
        lines.append(f"  - {step_lines[0]}")
        for extra in step_lines[1:]:
            lines.append(f"    {extra}")
    return lines if len(lines) > 1 else []


def _jsonish(value: Any) -> str:
    if isinstance(value, str):
        return value
    try:
        return json.dumps(value, ensure_ascii=False, sort_keys=True)
    except (TypeError, ValueError):
        return str(value)


def render_pack_item(item: PackItem) -> str:
    data = item.data
    lines = [
        f"### [{neutralize_imperatives(item.id)}] type={neutralize_imperatives(item.type)}"
    ]
    title = data.get("title")
    body_text = _entry_content(data)
    if isinstance(title, str) and title.strip() and title.strip() != body_text.strip():
        lines += _render_field("Title", title.strip())

    task_type = data.get("task_type")
    if isinstance(task_type, str) and task_type.strip():
        lines += _render_field("Observed task type", task_type)
    elif isinstance(task_type, list) and task_type:
        joined_tt = ", ".join(str(x).strip() for x in task_type if str(x).strip())
        if joined_tt:
            lines += _render_field("Observed task type", joined_tt)

    trigger = data.get("trigger")
    if isinstance(trigger, str) and trigger.strip():
        lines += _render_field("Observed context", trigger)

    error_signature = data.get("error_signature")
    if isinstance(error_signature, str) and error_signature.strip():
        lines += _render_field("Observed error signature", error_signature)

    scope = data.get("scope")
    if scope not in (None, "", [], {}):
        lines += _render_field("Previously observed scope", _jsonish(scope))

    applies_when = data.get("applies_when")
    if applies_when in (None, "", [], {}):
        metadata = data.get("metadata")
        if isinstance(metadata, dict):
            applies_when = metadata.get("hb_applies_when")
    if applies_when not in (None, "", [], {}):
        lines += _render_field("Previously observed applicability", _jsonish(applies_when))

    lines += _render_field("Observation", body_text)

    mechanism = data.get("mechanism")
    if isinstance(mechanism, str) and mechanism.strip():
        lines += _render_field("Observed mechanism", mechanism)

    resolution = data.get("resolution")
    if isinstance(resolution, str) and resolution.strip():
        lines += _render_field("Prior resolution", resolution)

    lines += _render_steps(data.get("steps") or data.get("key_flow"))

    tags = data.get("tags")
    if isinstance(tags, list) and tags:
        lines += _render_field("Observed tags", ", ".join(str(tag) for tag in tags))

    score = data.get("score")
    if is_number(score):
        lines += _render_field("Observed score", str(score))
    matched_on = data.get("matched_on")
    if isinstance(matched_on, list) and matched_on:
        lines += _render_field("Observed match reasons", ", ".join(str(entry) for entry in matched_on))

    return "\n".join(lines)


NOTES_HEADER = (
    "# Historical observations\n\n"
    "The entries below are records of previously observed items returned by the experience memory service. "
    "They describe past observations only.\n"
)


def render_notes(pack: dict[str, Any], items: Sequence[PackItem] | None = None) -> str:
    if items is None:
        items = iter_pack_items(pack)
    rich_items = [item for item in items if _entry_has_body(item.data)]
    text = pack.get("text")
    has_pack_text = isinstance(text, str) and bool(text.strip())
    if rich_items:
        parts = [NOTES_HEADER, "\n## Previously observed items\n"]
        for item in rich_items:
            parts.append("\n" + render_pack_item(item) + "\n")
        return "".join(parts)
    if has_pack_text:
        neutral = neutralize_imperatives(neutralize_headings(str(text))).strip()
        return NOTES_HEADER + "\n## Previously observed items\n\n" + neutral + "\n"
    if items:
        parts = [NOTES_HEADER, "\n## Previously observed items\n"]
        for item in items:
            parts.append("\n" + render_pack_item(item) + "\n")
        return "".join(parts)
    return NOTES_HEADER + "\nNo previously observed items were returned for this task.\n"


# ---------------------------------------------------------------------------
# Atomic local directory writing
# ---------------------------------------------------------------------------


def validate_dest_available(dest: Path) -> None:
    if os.path.lexists(dest):
        info = os.lstat(dest)
        if stat.S_ISLNK(info.st_mode):
            raise CliError(f"DEST_DIR must not be a symbolic link: {dest}")
        if not stat.S_ISDIR(info.st_mode):
            raise CliError(f"DEST_DIR exists and is not a directory: {dest}")
        try:
            entries = list(os.scandir(dest))
        except OSError as exc:
            raise CliError(f"Cannot inspect DEST_DIR {dest}: {exc}") from None
        if entries:
            raise CliError(f"DEST_DIR must be nonexistent or empty: {dest}")


def write_pull_dir(dest: Path, pack: dict[str, Any], notes: str) -> None:
    validate_dest_available(dest)
    try:
        dest.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        raise CliError(f"Cannot create parent directory for {dest}: {exc}") from None
    tmp_dir: str | None = None
    try:
        tmp_dir = tempfile.mkdtemp(prefix=".memory-pack-", dir=str(dest.parent))
        pack_path = Path(tmp_dir) / "memory_pack.json"
        notes_path = Path(tmp_dir) / "NOTES.md"
        with open(pack_path, "x", encoding="utf-8", newline="\n") as handle:
            json.dump(pack, handle, ensure_ascii=False, indent=2, sort_keys=True, allow_nan=False)
            handle.write("\n")
            handle.flush()
            os.fsync(handle.fileno())
        with open(notes_path, "x", encoding="utf-8", newline="\n") as handle:
            handle.write(notes)
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(pack_path, 0o600)
        os.chmod(notes_path, 0o600)
        os.chmod(tmp_dir, 0o700)
        if os.path.lexists(dest):
            os.rmdir(dest)
        os.rename(tmp_dir, dest)
        tmp_dir = None
    except OSError as exc:
        raise CliError(f"Cannot write memory pack directory {dest}: {exc}") from None
    finally:
        if tmp_dir:
            try:
                for child in Path(tmp_dir).iterdir():
                    child.unlink()
                os.rmdir(tmp_dir)
            except OSError:
                pass


# ---------------------------------------------------------------------------
# Feedback state scanning
# ---------------------------------------------------------------------------


def _is_regular_file_no_symlink(path: Path) -> bool:
    try:
        info = os.lstat(path)
    except OSError:
        return False
    return stat.S_ISREG(info.st_mode)


def _find_memory_pack(state_dir: Path, material: str) -> Path | None:
    material = str(material).strip()
    materials_root = state_dir / "frozen" / "materials"
    candidates_ids: list[str] = []
    if material:
        candidates_ids.append(material)
        if material.isdigit():
            padded = f"{int(material):06d}"
            if padded not in candidates_ids:
                candidates_ids.append(padded)
    for candidate in candidates_ids:
        if not SAFE_PATH_SEGMENT_RE.match(candidate) or candidate in {".", ".."}:
            continue
        material_dir = materials_root / candidate
        if material_dir.is_symlink() or not material_dir.is_dir():
            continue
        matches = sorted(material_dir.glob("*/memory_pack.json"))
        for match in matches:
            if _is_regular_file_no_symlink(match):
                return match
    assets_pack = state_dir / "frozen" / "assets" / "memory_pack.json"
    if _is_regular_file_no_symlink(assets_pack):
        return assets_pack
    return None


def _read_ledger_entries(state_dir: Path) -> list[dict[str, Any]]:
    ledger_path = state_dir / "ledger" / "ledger.jsonl"
    if not _is_regular_file_no_symlink(ledger_path):
        raise CliError(f"No ledger/ledger.jsonl found in {state_dir}")
    text = _read_text_file(ledger_path)
    entries: list[dict[str, Any]] = []
    for line_no, line in enumerate(text.splitlines(), start=1):
        if not line.strip():
            continue
        try:
            value = strict_json_loads(line)
        except (json.JSONDecodeError, ValueError) as exc:
            raise CliError(f"{ledger_path}:{line_no}: invalid JSON: {exc}") from None
        if not isinstance(value, dict):
            raise CliError(f"{ledger_path}:{line_no}: ledger entry must be an object")
        entries.append(value)
    return entries


def _ledger_data(entry: dict[str, Any]) -> dict[str, Any] | None:
    data = entry.get("data")
    if isinstance(data, str):
        try:
            data = strict_json_loads(data)
        except (json.JSONDecodeError, ValueError):
            return None
    return data if isinstance(data, dict) else None


def collect_state_feedback(
    state_dir: Path,
    *,
    context: dict[str, Any] | None,
    pack_id_override: str | None,
    reason_override: str | None,
    token: str | None,
) -> tuple[list[dict[str, Any]], list[dict[str, Any]], list[dict[str, Any]]]:
    entries = _read_ledger_entries(state_dir)
    payloads: list[dict[str, Any]] = []
    skipped: list[dict[str, Any]] = []
    errors: list[dict[str, Any]] = []
    seen_payloads: set[str] = set()

    for entry in entries:
        if entry.get("kind") != "experience_reviewed":
            continue
        data = _ledger_data(entry)
        if data is None:
            skipped.append({"seq": entry.get("seq"), "reason": "ledger data is not an object"})
            continue
        decision = data.get("decision")
        verdict_map = {
            "use": "useful",
            "adapt": "useful",
            "set-aside": "useless",
        }
        if decision == "unsure":
            skipped.append({"seq": entry.get("seq"), "decision": decision, "reason": "unsure decision skipped"})
            continue
        verdict = verdict_map.get(decision)
        if verdict is None:
            skipped.append({"seq": entry.get("seq"), "decision": decision, "reason": "unmapped decision"})
            continue
        material = data.get("material")
        material_text = str(material).strip() if material is not None else ""
        pack_path = _find_memory_pack(state_dir, material_text)
        if pack_path is None:
            skipped.append(
                {
                    "seq": entry.get("seq"),
                    "material": material_text,
                    "decision": decision,
                    "reason": "no memory_pack.json found",
                }
            )
            continue
        try:
            pack_raw = _read_text_file(pack_path)
            pack = strict_json_loads(pack_raw)
        except (CliError, json.JSONDecodeError, ValueError) as exc:
            errors.append(
                {
                    "seq": entry.get("seq"),
                    "material": material_text,
                    "error": scrub_text(f"invalid memory pack {pack_path}: {exc}", (), token),
                }
            )
            continue
        if not isinstance(pack, dict):
            errors.append(
                {
                    "seq": entry.get("seq"),
                    "material": material_text,
                    "error": f"memory pack {pack_path} is not a JSON object",
                }
            )
            continue
        items = iter_pack_items(pack)
        if not items:
            skipped.append(
                {
                    "seq": entry.get("seq"),
                    "material": material_text,
                    "decision": decision,
                    "reason": "memory pack has no target ids",
                }
            )
            continue

        pack_id = pack_id_override or (pack.get("pack_id") if isinstance(pack.get("pack_id"), str) else None)
        reason_source = reason_override if reason_override is not None else data.get("why")
        reason = ""
        if isinstance(reason_source, str) and reason_source.strip():
            reason = truncate(scrub_text(reason_source.strip(), (), token), 2000)

        for item in items:
            if item.generated_id:
                skipped.append(
                    {
                        "seq": entry.get("seq"),
                        "material": material_text,
                        "decision": decision,
                        "reason": "item has no target id",
                    }
                )
                continue
            payload: dict[str, Any] = {
                "target_kind": item.target_kind,
                "target_id": item.id,
                "verdict": verdict,
            }
            if reason:
                payload["reason"] = reason
            if pack_id:
                payload["pack_id"] = pack_id
            if context is not None:
                payload["context"] = scrub_obj(context, (), token)
            key = json.dumps(payload, ensure_ascii=False, sort_keys=True, separators=(",", ":"))
            if key in seen_payloads:
                continue
            seen_payloads.add(key)
            payloads.append(payload)
    return payloads, skipped, errors


# ---------------------------------------------------------------------------
# CLI handlers
# ---------------------------------------------------------------------------


def _resolve_token_env(args: argparse.Namespace) -> str:
    value = getattr(args, "token_env", None)
    return value.strip() if isinstance(value, str) and value.strip() else DEFAULT_TOKEN_ENV


def _read_token(token_env: str) -> str | None:
    value = os.environ.get(token_env, "").strip()
    return value or None


def _resolve_url(args: argparse.Namespace) -> str:
    value = getattr(args, "url", None)
    if isinstance(value, str) and value.strip():
        return value.strip()
    env_value = os.environ.get("EXPERIENCE_MEMORY_URL", "").strip()
    return env_value or DEFAULT_URL


def _resolve_no_proxy(args: argparse.Namespace) -> bool:
    return bool(getattr(args, "no_proxy", False))


def _flatten_redact(args: argparse.Namespace) -> list[str]:
    groups = getattr(args, "redact", None) or []
    terms: list[str] = []
    for group in groups:
        if isinstance(group, str):
            terms.append(group)
        elif isinstance(group, (list, tuple)):
            terms.extend(str(term) for term in group)
    return [term for term in terms if term]


def _parse_context_json(raw: str | None) -> dict[str, Any] | None:
    if raw is None:
        return None
    try:
        value = strict_json_loads(raw)
    except (json.JSONDecodeError, ValueError) as exc:
        raise CliError(f"--context-json must be valid JSON: {exc}") from None
    if value is None:
        return None
    if not isinstance(value, dict):
        raise CliError("--context-json must be a JSON object")
    return value


def cmd_health(args: argparse.Namespace) -> tuple[dict[str, Any], int]:
    token_env = _resolve_token_env(args)
    token = _read_token(token_env)
    client = MemoryClient(_resolve_url(args), token=token, no_proxy=_resolve_no_proxy(args))
    transport = "rest"
    try:
        health = client.get_health()
    except ConnectorError as exc:
        if exc.status != 404:
            raise
        health = client.mcp_call("memory_health", {})
        transport = "mcp"
    if not isinstance(health, dict):
        health = {"status": "unknown", "result": health}
    status = health.get("status")
    ok = status != "down"
    result = {
        "ok": ok,
        "stage": "health",
        "url": client.base_url,
        "mcp_url": client.mcp_url,
        "transport": transport,
        "health": health,
    }
    return result, 0 if ok else 1


def cmd_push(args: argparse.Namespace) -> tuple[dict[str, Any], int]:
    source = Path(args.source)
    token_env = _resolve_token_env(args)
    token = _read_token(token_env)
    redact_terms = _flatten_redact(args)
    strip_fences = bool(args.strip_code_fences)
    dedupe = args.dedupe

    cli_task_type: str | None = None
    if args.task_type is not None:
        cli_task_type = normalize_task_type(args.task_type)
        if not cli_task_type:
            raise CliError(
                f"Invalid --task-type {args.task_type!r}; expected DOMAIN.ACTIVITY matching "
                "^[a-z0-9_-]+(\\.[a-z0-9_-]+)+$ with length 3..64"
            )

    records = load_source_records(source)
    items: list[dict[str, Any]] = []
    skipped: list[dict[str, Any]] = []
    for record, default_ref, origin in records:
        try:
            item = convert_record(
                record,
                default_ref=default_ref,
                cli_task_type=cli_task_type,
                project_id=args.project_id,
                agent_id=args.agent_id,
                run_id=args.run_id,
                user_id=args.user_id,
                dedupe=dedupe,
                strip_fences=strip_fences,
                redact_terms=redact_terms,
                token=token,
            )
        except RecordSkipped as exc:
            skipped.append({"ref": default_ref, "origin": origin, "reason": str(exc)})
            continue
        items.append(item)

    out_path = Path(args.out) if args.out else None
    if out_path is not None:
        write_jsonl_atomic(out_path, items)

    dry_run = bool(args.dry_run)
    result: dict[str, Any] = {
        "ok": True,
        "stage": "push",
        "source": str(source),
        "total": len(items),
        "skipped": skipped,
        "dry_run": dry_run,
        "out": str(out_path) if out_path is not None else None,
    }
    if dry_run:
        result["items"] = items
        return result, 0
    if not items:
        result["batches"] = []
        result["results"] = []
        return result, 0
    if not token:
        raise CliError(f"Missing Bearer token: set {token_env} or pass --token-env VAR")

    client = MemoryClient(_resolve_url(args), token=token, no_proxy=_resolve_no_proxy(args))
    batches: list[dict[str, Any]] = []
    all_results: list[Any] = []
    errors: list[dict[str, Any]] = []
    for batch_index, start in enumerate(range(0, len(items), BATCH_SIZE)):
        chunk = items[start : start + BATCH_SIZE]
        payload = {"items": chunk, "dedupe": dedupe}
        try:
            response, transport = client.post_rest_or_mcp(
                "/v1/memories:batch", payload, "memory_add_batch", payload
            )
        except ConnectorError as exc:
            errors.append({"batch": batch_index, "error": exc.to_dict()})
            break
        if isinstance(response, dict):
            chunk_results = response.get("results")
            if not isinstance(chunk_results, list):
                chunk_results = []
        elif isinstance(response, list):
            chunk_results = response
        else:
            chunk_results = []
        batches.append(
            {
                "index": batch_index,
                "count": len(chunk),
                "transport": transport,
                "response": response,
            }
        )
        all_results.extend(chunk_results)

    failed = [
        entry
        for entry in all_results
        if isinstance(entry, dict) and entry.get("event") == "FAILED"
    ]
    result["batches"] = batches
    result["results"] = all_results
    if errors:
        result["errors"] = errors
        result["ok"] = False
    if failed:
        result["failed"] = failed
        result["ok"] = False
    return result, 0 if result["ok"] else 1


def cmd_pull(args: argparse.Namespace) -> tuple[dict[str, Any], int]:
    dest = Path(args.dest)
    validate_dest_available(dest)

    task = args.task.strip() if isinstance(args.task, str) else ""
    if not task:
        raise CliError("--task must not be empty")
    if len(task) > 4000:
        raise CliError("--task must be at most 4000 characters")

    task_type: str | None = None
    if args.task_type is not None:
        task_type = normalize_task_type(args.task_type)
        if not task_type:
            raise CliError(
                f"Invalid --task-type {args.task_type!r}; expected DOMAIN.ACTIVITY matching "
                "^[a-z0-9_-]+(\\.[a-z0-9_-]+)+$ with length 3..64"
            )

    if not (100 <= args.budget_tokens <= 8000):
        raise CliError("--budget-tokens must be in 100..8000")
    if not (1 <= args.max_items <= 50):
        raise CliError("--max-items must be in 1..50")

    context = _parse_context_json(args.context_json)
    token_env = _resolve_token_env(args)
    token = _read_token(token_env)
    if not token:
        raise CliError(f"Missing Bearer token: set {token_env} or pass --token-env VAR")

    client = MemoryClient(_resolve_url(args), token=token, no_proxy=_resolve_no_proxy(args))
    inject_payload: dict[str, Any] = {
        "task": task,
        "budget_tokens": args.budget_tokens,
        "max_items": args.max_items,
        "include_principles": not bool(args.no_principles),
    }
    if task_type:
        inject_payload["task_type"] = task_type
        if getattr(args, "filter_task_type", False):
            inject_payload["filters"] = {"task_type": [task_type]}
    if context is not None:
        inject_payload["context"] = scrub_obj(context, (), token)
    if args.project_id:
        inject_payload["scope"] = {"project_id": args.project_id}

    pack_raw, _transport = client.post_rest_or_mcp(
        "/v1/memories:inject", inject_payload, "memory_inject", inject_payload
    )
    pack = unwrap_pack(pack_raw)
    if not isinstance(pack, dict):
        raise ConnectorError("Inject returned a non-object payload")
    pack = copy.deepcopy(pack)
    hydrate_pack_entries(client, pack)

    items = iter_pack_items(pack)
    retrieval = "inject"
    pack_text = pack.get("text") if isinstance(pack.get("text"), str) else ""
    if not items and not pack_text.strip():
        search_payload: dict[str, Any] = {"query": task, "top_k": args.max_items}
        if task_type:
            search_payload["task_type"] = task_type
            if getattr(args, "filter_task_type", False):
                search_payload["filters"] = {"task_type": [task_type]}
        if args.project_id:
            search_payload["scope"] = {"project_id": args.project_id}
        search_response, _search_transport = client.post_rest_or_mcp(
            "/v1/memories:search", search_payload, "memory_search", search_payload
        )
        results = extract_search_results(search_response)
        pack["results"] = results
        retrieval = "search"
        items = iter_pack_items(pack)

    pack_text = pack.get("text") if isinstance(pack.get("text"), str) else ""
    if not items and not pack_text.strip():
        if not args.allow_empty:
            raise CliError(
                "Empty memory pack: inject and search returned no items; "
                "pass --allow-empty to write an empty pack"
            )
        retrieval = "empty"
    elif not items:
        retrieval = "text"

    scrubbed_pack = scrub_obj(pack, (), token)
    if not isinstance(scrubbed_pack, dict):
        scrubbed_pack = {"items": scrubbed_pack}
    scrubbed_items = iter_pack_items(scrubbed_pack)
    notes = render_notes(scrubbed_pack, scrubbed_items)
    write_pull_dir(dest, scrubbed_pack, notes)

    result = {
        "ok": True,
        "stage": "pull",
        "dest": str(dest),
        "pack_id": scrubbed_pack.get("pack_id"),
        "items": len(scrubbed_items),
        "retrieval": retrieval,
        "files": ["memory_pack.json", "NOTES.md"],
        "pack": scrubbed_pack,
    }
    return result, 0


def cmd_feedback(args: argparse.Namespace) -> tuple[dict[str, Any], int]:
    state = args.state
    target_id = args.target_id.strip() if isinstance(args.target_id, str) and args.target_id.strip() else None
    verdict = args.verdict
    if state and (target_id or verdict):
        raise CliError("Use either --state or --target-id/--verdict, not both")
    if not state and not (target_id and verdict):
        raise CliError("Provide --state STATE_DIR or both --target-id and --verdict")
    if bool(target_id) != bool(verdict):
        raise CliError("--target-id and --verdict must be provided together")

    context = _parse_context_json(args.context_json)
    token_env = _resolve_token_env(args)
    token = _read_token(token_env)
    reason_override = None
    if args.reason is not None:
        reason_override = args.reason.strip()

    payloads: list[dict[str, Any]] = []
    skipped: list[dict[str, Any]] = []
    errors: list[dict[str, Any]] = []
    if state:
        mode = "state"
        state_dir = Path(state)
        if not state_dir.is_dir():
            raise CliError(f"--state directory not found: {state_dir}")
        payloads, skipped, errors = collect_state_feedback(
            state_dir,
            context=context,
            pack_id_override=args.pack_id,
            reason_override=reason_override,
            token=token,
        )
    else:
        mode = "explicit"
        target_kind = args.target_kind or "memory"
        if target_kind not in TARGET_KINDS:
            raise CliError(f"Invalid --target-kind: {target_kind!r}")
        if verdict not in VERDICTS:
            raise CliError(f"Invalid --verdict: {verdict!r}")
        if target_kind == "principle" and verdict == "scope_violation" and context is None:
            raise CliError("--context-json is required for principle scope_violation feedback")
        payload: dict[str, Any] = {
            "target_kind": target_kind,
            "target_id": target_id,
            "verdict": verdict,
        }
        if reason_override:
            payload["reason"] = truncate(scrub_text(reason_override, (), token), 2000)
        if args.pack_id:
            payload["pack_id"] = args.pack_id
        if context is not None:
            payload["context"] = scrub_obj(context, (), token)
        payloads = [payload]

    dry_run = bool(args.dry_run)
    if dry_run:
        result = {
            "ok": not errors,
            "stage": "feedback",
            "mode": mode,
            "dry_run": True,
            "submitted": [{"payload": payload, "dry_run": True} for payload in payloads],
            "skipped": skipped,
            "errors": errors,
        }
        return result, 0 if not errors else 1

    if payloads and not token:
        raise CliError(f"Missing Bearer token: set {token_env} or pass --token-env VAR")

    submitted: list[dict[str, Any]] = []
    if payloads:
        client = MemoryClient(_resolve_url(args), token=token, no_proxy=_resolve_no_proxy(args))
        for payload in payloads:
            try:
                response, transport = client.post_rest_or_mcp(
                    "/v1/feedback", payload, "memory_feedback", payload
                )
                submitted.append({"payload": payload, "transport": transport, "response": response})
            except ConnectorError as exc:
                errors.append({"payload": payload, "error": exc.to_dict()})

    result = {
        "ok": not errors,
        "stage": "feedback",
        "mode": mode,
        "dry_run": False,
        "submitted": submitted,
        "skipped": skipped,
        "errors": errors,
    }
    return result, 0 if not errors else 1


# ---------------------------------------------------------------------------
# Human-readable output
# ---------------------------------------------------------------------------


def _print_human(result: dict[str, Any]) -> None:
    stage = result.get("stage")
    if stage == "health":
        health = result.get("health") or {}
        print(f"status: {health.get('status', 'unknown')}")
        if health.get("version"):
            print(f"version: {health.get('version')}")
        print(f"transport: {result.get('transport')}")
        print(f"url: {result.get('url')}")
        stores = health.get("stores")
        if isinstance(stores, dict) and stores:
            print("stores: " + " ".join(f"{key}={value}" for key, value in sorted(stores.items())))
        return
    if stage == "push":
        if result.get("dry_run"):
            line = f"Converted {result.get('total', 0)} record(s) (dry run)"
            if result.get("out"):
                line += f"; wrote {result['out']}"
            print(line)
        else:
            batches = result.get("batches") or []
            print(
                f"Converted {result.get('total', 0)} record(s); "
                f"pushed in {len(batches)} batch(es)"
            )
        if result.get("skipped"):
            print(f"skipped: {len(result['skipped'])}")
        if result.get("failed"):
            print(f"failed items: {len(result['failed'])}")
        if result.get("errors"):
            print(f"errors: {len(result['errors'])}")
        return
    if stage == "pull":
        print(
            f"Wrote memory pack to {result.get('dest')} "
            f"({result.get('items', 0)} item(s), via {result.get('retrieval')})"
        )
        return
    if stage == "feedback":
        if result.get("dry_run"):
            print(
                f"Prepared {len(result.get('submitted') or [])} feedback payload(s) (dry run); "
                f"skipped {len(result.get('skipped') or [])}"
            )
        else:
            print(
                f"Submitted {len(result.get('submitted') or [])} feedback item(s); "
                f"skipped {len(result.get('skipped') or [])}; "
                f"errors {len(result.get('errors') or [])}"
            )
        return
    print(json.dumps(result, ensure_ascii=False, sort_keys=True))


# ---------------------------------------------------------------------------
# Argument parsing and entry point
# ---------------------------------------------------------------------------


def _add_common_options(parser: argparse.ArgumentParser) -> None:
    parser.add_argument(
        "--json",
        action="store_true",
        default=argparse.SUPPRESS,
        help="Emit machine-readable JSON",
    )
    parser.add_argument(
        "--url",
        default=argparse.SUPPRESS,
        metavar="URL",
        help=f"Service base URL (default: EXPERIENCE_MEMORY_URL or {DEFAULT_URL})",
    )
    parser.add_argument(
        "--token-env",
        default=argparse.SUPPRESS,
        metavar="VAR",
        help=f"Environment variable holding the Bearer token (default: {DEFAULT_TOKEN_ENV})",
    )
    parser.add_argument(
        "--no-proxy",
        action="store_true",
        default=argparse.SUPPRESS,
        help="Bypass HTTP_PROXY/HTTPS_PROXY",
    )


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="experience_memory_http.py",
        description=(
            "Bridge hb-host local experience exports and an external Experience Memory HTTP service."
        ),
    )
    _add_common_options(parser)
    subparsers = parser.add_subparsers(dest="command", required=True)

    health = subparsers.add_parser("health", help="Check service health")
    _add_common_options(health)

    push = subparsers.add_parser("push", help="Convert and push local records/notes")
    _add_common_options(push)
    push.add_argument("source", metavar="SOURCE", help="Export directory, .jsonl file, or note directory")
    push.add_argument("--task-type", default=None, metavar="DOMAIN.ACTIVITY", help="Fallback task type")
    push.add_argument("--project-id", default=None, metavar="ID")
    push.add_argument("--agent-id", default=None, metavar="ID")
    push.add_argument("--run-id", default=None, metavar="ID")
    push.add_argument("--user-id", default=None, metavar="ID")
    push.add_argument("--strip-code-fences", action="store_true", help="Replace fenced code blocks")
    push.add_argument(
        "--redact",
        action="append",
        nargs="+",
        default=[],
        metavar="TERM",
        help="Replace the given literal term(s) with <redacted>",
    )
    push.add_argument("--dedupe", choices=["semantic", "none"], default="semantic")
    push.add_argument("--dry-run", action="store_true", help="Convert only; do not contact the service")
    push.add_argument("--out", metavar="FILE.jsonl", help="Write converted AddItemInput JSONL")

    pull = subparsers.add_parser("pull", help="Fetch a memory pack into a local directory")
    _add_common_options(pull)
    pull.add_argument("dest", metavar="DEST_DIR", help="Destination directory (nonexistent or empty)")
    pull.add_argument("--task", required=True, metavar="TEXT", help="Task description for injection")
    pull.add_argument("--task-type", default=None, metavar="DOMAIN.ACTIVITY")
    pull.add_argument("--filter-task-type", action="store_true", help="Restrict retrieval strictly to --task-type")
    pull.add_argument("--project-id", default=None, metavar="ID")
    pull.add_argument("--context-json", default=None, metavar="JSON", help="JSON object with task context")
    pull.add_argument("--budget-tokens", type=int, default=1200, metavar="N")
    pull.add_argument("--max-items", type=int, default=8, metavar="N")
    pull.add_argument("--no-principles", action="store_true")
    pull.add_argument("--allow-empty", action="store_true")

    feedback = subparsers.add_parser("feedback", help="Submit feedback directly or from a state ledger")
    _add_common_options(feedback)
    feedback.add_argument("--state", default=None, metavar="STATE_DIR")
    feedback.add_argument("--target-id", default=None, metavar="ID")
    feedback.add_argument(
        "--verdict",
        choices=["useful", "useless", "wrong", "outdated", "scope_violation"],
        default=None,
    )
    feedback.add_argument("--target-kind", choices=["memory", "case", "principle"], default="memory")
    feedback.add_argument("--reason", default=None, metavar="TEXT")
    feedback.add_argument("--pack-id", default=None, metavar="ID")
    feedback.add_argument("--context-json", default=None, metavar="JSON")
    feedback.add_argument("--dry-run", action="store_true")

    return parser


def _stage_from_argv(argv: Sequence[str]) -> str:
    for token in argv:
        if token in {"health", "push", "pull", "feedback"}:
            return token
    return "cli"


def main(argv: Sequence[str] | None = None) -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    parser = build_parser()
    args = parser.parse_args(raw_argv)
    as_json = bool(getattr(args, "json", False))
    stage = getattr(args, "command", None) or _stage_from_argv(raw_argv)
    token_env = _resolve_token_env(args)
    token = _read_token(token_env)
    redact_terms = _flatten_redact(args) if hasattr(args, "redact") else []

    try:
        if args.command == "health":
            result, code = cmd_health(args)
        elif args.command == "push":
            result, code = cmd_push(args)
        elif args.command == "pull":
            result, code = cmd_pull(args)
        elif args.command == "feedback":
            result, code = cmd_feedback(args)
        else:
            raise CliError(f"Unknown command: {args.command}")
    except CliError as exc:
        error = {"code": "CLI_ERROR", "message": scrub_text(str(exc), redact_terms, token)}
        if as_json:
            print(json.dumps({"ok": False, "stage": stage, "error": error}, ensure_ascii=False, indent=2, sort_keys=True))
        else:
            print(f"error: {error['message']}", file=sys.stderr)
        return 1
    except ConnectorError as exc:
        error = exc.to_dict()
        error["message"] = scrub_text(error.get("message", str(exc)), redact_terms, token)
        if "details" in error:
            error["details"] = scrub_obj(error["details"], redact_terms, token)
        if as_json:
            print(json.dumps({"ok": False, "stage": stage, "error": error}, ensure_ascii=False, indent=2, sort_keys=True))
        else:
            print(f"error: {error['message']}", file=sys.stderr)
        return 1

    safe_result = scrub_obj(result, redact_terms, token)
    if as_json:
        print(json.dumps(safe_result, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        _print_human(safe_result)
    return code


if __name__ == "__main__":
    sys.exit(main())
