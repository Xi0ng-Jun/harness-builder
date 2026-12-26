#!/usr/bin/env python3
"""Unit and mock-server integration tests for tools/connectors/experience_memory_http.py."""
from __future__ import annotations

import importlib.util
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import threading
import unittest
from unittest import mock

CONNECTOR_PATH = Path(__file__).resolve().parent / "experience_memory_http.py"
_SPEC = importlib.util.spec_from_file_location("experience_memory_http", CONNECTOR_PATH)
assert _SPEC and _SPEC.loader
conn = importlib.util.module_from_spec(_SPEC)
sys.modules[_SPEC.name] = conn
_SPEC.loader.exec_module(conn)

ALLOWED_ADD_KEYS = {
    "content", "experience_type", "task_type", "task_type_confidence",
    "task_type_source", "title", "scope", "granularity", "tool", "step_ref",
    "tags", "trigger", "steps", "error_signature", "resolution", "evidence",
    "confidence", "verified", "source", "expires_at", "metadata", "infer",
    "dedupe", "client_request_id",
}
TASK_TYPE_RE = re.compile(r"^[a-z0-9_-]+(\.[a-z0-9_-]+)+$")


class MockMemoryState:
    def __init__(self, *, mcp_only: bool = False, empty_inject: bool = False,
                 search_hits: bool = False, stub_inject: bool = False):
        self.mcp_only = mcp_only
        self.empty_inject = empty_inject
        self.search_hits = search_hits
        self.stub_inject = stub_inject
        self.token = "tok_unit_8765"
        self.batches: list[list[dict]] = []
        self.stored: list[dict] = []
        self.feedbacks: list[dict] = []


def make_handler(state: MockMemoryState):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def _json(self, status: int, body: dict):
            raw = json.dumps(body, ensure_ascii=False).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(raw)

        def _check_auth(self) -> bool:
            if self.headers.get("Authorization") != f"Bearer {state.token}":
                self._json(401, {"code": "UNAUTHORIZED", "message": "invalid token"})
                return False
            return True

        def do_GET(self):
            if not state.mcp_only and self.path.startswith("/v1/health"):
                self._json(200, {"status": "ok", "version": "1.1.0"})
                return
            if not state.mcp_only and self.path.startswith("/v1/memories/mem_"):
                if not self._check_auth():
                    return
                mid = self.path.rsplit("/", 1)[-1]
                idx = int(mid.split("_")[-1]) - 1
                if 0 <= idx < len(state.stored):
                    rec = dict(state.stored[idx], id=mid)
                    self._json(200, {"memory": rec, "quality": {}})
                    return
            if not state.mcp_only and self.path.startswith("/v1/cases/case_"):
                if not self._check_auth():
                    return
                cid = self.path.rsplit("/", 1)[-1]
                self._json(200, {"case": {"case_id": cid, "outcome": "success", "pillars": ["Rescore timeout runs first"]}})
                return
            self._json(404, {"code": "NOT_FOUND", "message": "not found"})

        def do_POST(self):
            length = int(self.headers.get("Content-Length", "0"))
            payload = json.loads(self.rfile.read(length).decode("utf-8") or "{}")
            if self.path == "/mcp":
                params = payload.get("params") or {}
                tname = params.get("name")
                args = params.get("arguments") or {}
                if tname == "memory_health":
                    self._json(200, {"jsonrpc": "2.0", "id": 1, "result": {"structuredContent": {"status": "ok", "version": "1.1.0-mcp"}}})
                    return
                if not self._check_auth():
                    return
                if tname == "memory_add_batch":
                    res = self._handle_batch(args)
                    if res is not None:
                        self._json(200, {"jsonrpc": "2.0", "id": 1, "result": {"structuredContent": res}})
                    return
                if tname == "memory_inject":
                    self._json(200, {"jsonrpc": "2.0", "id": 1, "result": {"structuredContent": self._build_inject()}})
                    return
            if state.mcp_only:
                self._json(404, {"code": "NOT_FOUND", "message": "rest disabled"})
                return
            if not self._check_auth():
                return
            if self.path == "/v1/memories:batch":
                res = self._handle_batch(payload)
                if res is not None:
                    self._json(200, res)
                return
            if self.path == "/v1/memories:inject":
                self._json(200, self._build_inject())
                return
            if self.path == "/v1/memories:search":
                results = []
                if state.search_hits:
                    for i, m in enumerate(state.stored, 1):
                        results.append({"memory": {"id": f"mem_s_{i}", "content": m["content"], "experience_type": m["experience_type"]}, "score": 0.9})
                self._json(200, {"request_id": "req_s", "results": results})
                return
            if self.path == "/v1/feedback":
                state.feedbacks.append(payload)
                self._json(200, {"target_id": payload["target_id"], "target_kind": payload["target_kind"], "quality": {}})
                return
            self._json(404, {"code": "NOT_FOUND", "message": self.path})

        def _handle_batch(self, body: dict) -> dict | None:
            items = body.get("items") or []
            if len(items) > 50:
                self._json(400, {"code": "INVALID_ARGUMENT", "message": "batch > 50"})
                return None
            out_res = []
            for it in items:
                extra = set(it.keys()) - ALLOWED_ADD_KEYS
                if extra:
                    self._json(400, {"code": "INVALID_ARGUMENT", "message": f"extra keys: {extra}"})
                    return None
                if not TASK_TYPE_RE.match(str(it.get("task_type", ""))):
                    self._json(400, {"code": "INVALID_ARGUMENT", "message": f"bad task_type: {it.get('task_type')}"})
                    return None
                state.stored.append(it)
                out_res.append({"id": f"mem_{len(state.stored):03d}", "event": "ADD", "duplicate_of": None})
            state.batches.append(items)
            return {"request_id": "req_b", "results": out_res, "succeeded": len(out_res), "failed": 0, "warnings": []}

        def _build_inject(self) -> dict:
            if state.empty_inject:
                return {"pack_id": "inj_empty", "text": "", "sections": {"strong": [], "weak": []}}
            if state.stub_inject:
                weak_stubs = [
                    {"guidance_strength": "weak", "id": f"mem_{i:03d}", "kind": "memory",
                     "reason": "no active principle matched", "score": 1.2, "tokens": 180}
                    for i in range(1, len(state.stored) + 1)
                ]
                weak_stubs.append(
                    {"guidance_strength": "weak", "id": "case_abc123", "kind": "case",
                     "reason": "no active principle matched", "score": 0.76, "tokens": 25}
                )
                return {
                    "pack_id": "inj_stub_01",
                    "task_match": {"task_type": "eda.rtl_design", "task_type_confidence": 1.0},
                    "text": "## Reference\nStub fallback text",
                    "sections": {"strong": [], "weak": weak_stubs},
                }
            weak = [{"memory": {"id": f"mem_{i:03d}", "experience_type": m["experience_type"], "content": m["content"]}} for i, m in enumerate(state.stored, 1)]
            return {
                "pack_id": "inj_bundle_01",
                "task_match": {"task_type": "eda.rtl_design", "confidence": 0.91},
                "text": "## Constraints (MUST follow within scope)\n必须遵守\n## Reference\nhistorical note",
                "sections": {
                    "strong": [{"principle_id": "pr_001", "statement": "Run static lint before full simulation"}],
                    "weak": weak,
                },
            }

    return Handler


class ConnectorHTTPTests(unittest.TestCase):
    def _start_server(self, state: MockMemoryState):
        srv = ThreadingHTTPServer(("127.0.0.1", 0), make_handler(state))
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        return f"http://127.0.0.1:{srv.server_address[1]}"

    def test_push_chunking_redaction_and_neutral_pull(self):
        st = MockMemoryState()
        url = self._start_server(st)
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            export_dir = root / "hb_export"
            export_dir.mkdir()
            rows = []
            for i in range(62):
                rows.append(json.dumps({
                    "record_id": f"hb-000001-e{i}",
                    "project": "demo-proj",
                    "experience_type": "pitfall" if i == 0 else "note",  # missing error_signature -> downgrade to note
                    "task_type": ["EDA/RTL Design"],
                    "title": f"Finding {i} on secret_task_42",
                    "content": f"Note {i} key sk-secret1234567890abcdef on secret_task_42\n```verilog\nmodule x; endmodule\n```",
                    "evidence": [{"experiment": "000001", "record": i + 1, "hash": "sha256:abc"}],
                    "source_experiment": "000001",
                }))
            (export_dir / "records.jsonl").write_text("\n".join(rows) + "\n", encoding="utf-8")

            # Dry-run works without token
            dry_out = root / "dry.jsonl"
            with mock.patch.dict(os.environ, {}, clear=False):
                os.environ.pop("EXPERIENCE_MEMORY_TOKEN", None)
                rc = conn.main([
                    "push", str(export_dir), "--task-type", "eda.rtl_design",
                    "--strip-code-fences", "--redact", "secret_task_42",
                    "--dry-run", "--out", str(dry_out), "--json",
                ])
                self.assertEqual(rc, 0)
            self.assertEqual(len(dry_out.read_text("utf-8").strip().splitlines()), 62)

            with mock.patch.dict(os.environ, {"EXPERIENCE_MEMORY_URL": url + "/mcp", "EXPERIENCE_MEMORY_TOKEN": st.token}):
                self.assertEqual(conn.main(["health", "--json"]), 0)
                rc = conn.main([
                    "push", str(export_dir), "--task-type", "eda.rtl_design",
                    "--project-id", "hb-cvdp", "--strip-code-fences", "--redact", "secret_task_42", "--json",
                ])
                self.assertEqual(rc, 0)
                self.assertEqual(len(st.batches), 2)
                self.assertEqual(len(st.stored), 62)
                first = st.stored[0]
                self.assertEqual(first["experience_type"], "note")
                self.assertNotIn("secret_task_42", first["content"])
                self.assertNotIn("sk-secret", first["content"])
                self.assertNotIn("module x", first["content"])
                self.assertIn("hb_evidence", first["metadata"])

                pulled = root / "pulled_pack"
                self.assertEqual(conn.main(["pull", str(pulled), "--task", "RTL bugfix harness", "--json"]), 0)
                notes = (pulled / "NOTES.md").read_text("utf-8")
                self.assertNotIn("MUST follow", notes)
                self.assertNotIn("必须遵守", notes)
                self.assertIn("pr_001", notes)
                self.assertIn("mem_001", notes)

                # Voluntary ledger review -> feedback
                s2_state = root / "stage2_state"
                mat_dir = s2_state / "frozen/materials/000000/pulled_pack"
                mat_dir.mkdir(parents=True)
                (s2_state / "ledger").mkdir(parents=True)
                (mat_dir / "memory_pack.json").write_bytes((pulled / "memory_pack.json").read_bytes())
                (s2_state / "ledger/ledger.jsonl").write_text(
                    json.dumps({"seq": 1, "kind": "experience_reviewed", "data": {"material": "000000", "decision": "use", "why": "lint helped"}}) + "\n"
                    + json.dumps({"seq": 2, "kind": "experience_reviewed", "data": {"material": "000000", "decision": "unsure", "why": "skip"}}) + "\n",
                    encoding="utf-8",
                )
                # Note: latest review for 000000 is unsure -> 0 sent; if latest is adapt -> useful sent
                (s2_state / "ledger/ledger.jsonl").write_text(
                    json.dumps({"seq": 1, "kind": "experience_reviewed", "data": {"material": "000000", "decision": "adapt", "why": "adapted lint"}}) + "\n",
                    encoding="utf-8",
                )
                self.assertEqual(conn.main(["feedback", "--state", str(s2_state), "--json"]), 0)
                self.assertGreaterEqual(len(st.feedbacks), 2)
                self.assertTrue(all(fb["verdict"] == "useful" for fb in st.feedbacks))

    def test_empty_inject_search_fallback_and_refusal(self):
        st_empty = MockMemoryState(empty_inject=True, search_hits=False)
        url_empty = self._start_server(st_empty)
        with tempfile.TemporaryDirectory() as td, mock.patch.dict(
            os.environ, {"EXPERIENCE_MEMORY_URL": url_empty, "EXPERIENCE_MEMORY_TOKEN": st_empty.token}
        ):
            self.assertNotEqual(conn.main(["pull", str(Path(td) / "p1"), "--task", "query", "--json"]), 0)
            self.assertEqual(conn.main(["pull", str(Path(td) / "p2"), "--task", "query", "--allow-empty", "--json"]), 0)

        st_fb = MockMemoryState(empty_inject=True, search_hits=True)
        st_fb.stored.append({"content": "Fresh L0 note before dreaming", "experience_type": "note"})
        url_fb = self._start_server(st_fb)
        with tempfile.TemporaryDirectory() as td, mock.patch.dict(
            os.environ, {"EXPERIENCE_MEMORY_URL": url_fb, "EXPERIENCE_MEMORY_TOKEN": st_fb.token}
        ):
            dest = Path(td) / "p_search"
            self.assertEqual(conn.main(["pull", str(dest), "--task", "Fresh L0", "--json"]), 0)
            self.assertIn("Fresh L0 note before dreaming", (dest / "NOTES.md").read_text("utf-8"))

    def test_mcp_jsonrpc_fallback_when_rest_404(self):
        st_mcp = MockMemoryState(mcp_only=True)
        url_mcp = self._start_server(st_mcp)
        with tempfile.TemporaryDirectory() as td, mock.patch.dict(
            os.environ, {"EXPERIENCE_MEMORY_URL": url_mcp, "EXPERIENCE_MEMORY_TOKEN": st_mcp.token}
        ):
            note_dir = Path(td) / "notes"
            note_dir.mkdir()
            (note_dir / "a.md").write_text("# Step Guide\n1. Run lint\n2. Run sim\n", encoding="utf-8")
            self.assertEqual(conn.main(["health", "--json"]), 0)
            self.assertEqual(conn.main(["push", str(note_dir), "--task-type", "eda.rtl_design", "--json"]), 0)
            self.assertEqual(len(st_mcp.stored), 1)
            dest = Path(td) / "mcp_pull"
            self.assertEqual(conn.main(["pull", str(dest), "--task", "RTL lint", "--json"]), 0)
            self.assertTrue((dest / "NOTES.md").is_file())

    def test_v110_citation_stub_hydration_and_case_kind(self):
        st = MockMemoryState(stub_inject=True)
        url = self._start_server(st)
        with tempfile.TemporaryDirectory() as td, mock.patch.dict(
            os.environ, {"EXPERIENCE_MEMORY_URL": url, "EXPERIENCE_MEMORY_TOKEN": st.token}
        ):
            root = Path(td)
            exp = root / "exp"
            exp.mkdir()
            (exp / "records.jsonl").write_text(
                json.dumps({
                    "record_id": "hb-scenario-e0",
                    "project": "scenario",
                    "experience_type": "note",
                    "title": "Diagnose hidden grader compile-manifest mismatch",
                    "content": "Check all RTL files listed in compile manifest before running Verilator.",
                }) + "\n",
                encoding="utf-8",
            )
            self.assertEqual(conn.main(["push", str(exp), "--task-type", "eda.rtl_design", "--json"]), 0)
            self.assertNotIn("project_id", st.stored[0].get("scope", {}))
            pulled = root / "pulled_v110"
            self.assertEqual(conn.main([
                "pull", str(pulled), "--task", "Multi-file RTL repo harness",
                "--task-type", "eda.rtl_design", "--filter-task-type", "--json",
            ]), 0)
            notes = (pulled / "NOTES.md").read_text("utf-8")
            self.assertIn("Check all RTL files listed in compile manifest", notes)
            self.assertIn("Rescore timeout runs first", notes)
            self.assertNotIn('"guidance_strength"', notes)


if __name__ == "__main__":
    unittest.main()
