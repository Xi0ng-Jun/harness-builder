// Package trace exports normalized harness trajectories as described in
// docs/io-contract.md section 3.1.1.
//
// Normalize reads a product's native session/transcript files (read-only),
// copies the transcript files into OutDir/raw, and writes a cross-product
// event stream to OutDir/trace.jsonl. Products with no known adapter, or
// sources without any parseable records, are exported as raw-only: the trace
// starts with a trace_meta event and the raw transcripts are still copied.
//
// Event vocabulary (one JSON object per line, step increasing from 0):
//
//	run_start, message, tool_call, tool_result, usage, score, run_end
//
// Supported adapters (unknown products fall back to raw-only):
//
//   - claude-code: stream-json stdout (type system/assistant/user/result) and
//     ~/.claude/projects/<slug>/<session>.jsonl session files. Stream files are
//     preferred when both are present.
//   - codex: "codex exec --json" stdout (thread/turn/item events) and
//     CODEX_HOME rollout logs (event_msg item_completed/token_count, with
//     response_item fallback). Exec stdout is preferred when both are present;
//     token_count is preferred over token_usage_record to avoid double
//     counting usage.
//   - dsh: headless --json stdout NDJSON (session/status/thinking/tool_call/
//     tool_result/final) and uncompressed session.v4.jsonl event logs. Stdout
//     NDJSON is preferred. DSH_HOME session logs are usually zstd-compressed;
//     compressed logs are copied raw but not decompressed (no external
//     dependencies), so a source with only compressed logs is raw-only.
//   - portable: HB's built-in runtime writes no native chat transcript. Its
//     observable operations are projected from session ledger.jsonl op_request/
//     op_done/op_refused records and the ops/requests|responses/<id>.json
//     directory protocol. A portable source without operations is raw-only.
//
// Raw-copy policy:
//
//   - Only transcript/session/log files are copied (JSONL/NDJSON, compressed
//     JSONL logs, .log/.stdout transcript streams, plus portable ops logs).
//   - Auth, credential, key, settings and environment files are never copied,
//     regardless of where they appear in the source tree.
//   - Symlinks and special files are skipped; directories are never followed
//     through symlinks. The source tree is only read, never modified.
//   - Relative paths are preserved below OutDir/raw after each path segment
//     is sanitized to [A-Za-z0-9._-].
//
// Secret scrubbing:
//
// Event content is recursively scrubbed before it is written to trace.jsonl
// (and before a truncated tool output ref file is written). The simple,
// documented patterns are:
//
//   - PEM private key blocks -> [REDACTED PRIVATE KEY]
//   - Bearer/Basic authorization values -> "<scheme> [REDACTED]"
//   - well-known provider key prefixes (sk-, ghp_/github_pat_, AKIA, AIza,
//     xox*-) -> [REDACTED]
//   - key=value/assignment forms for api_key, token, secret, password,
//     authorization and close variants -> "key=[REDACTED]"
//   - scalar values under obvious secret-bearing object keys (authorization,
//     api_key, x-api-key, access_token, token, secret, password, credential,
//     cookie, private_key, client_secret, ...) -> [REDACTED]
//
// Raw transcript files are kept verbatim as the fact source; consumers that
// need the original bytes should read OutDir/raw. Auth and config files are
// not copied at all. Event content and tool-output refs are scrubbed.
//
// Truncation:
//
// tool_result output is inline in trace.jsonl only up to MaxOutput bytes
// (4096 when MaxOutput <= 0). Longer output is written in full (after the
// same scrubbing) to OutDir/raw/tool/<sanitized-unique-id>.txt and the event
// carries "truncated": true and "ref": "raw/tool/<id>.txt".
package trace
