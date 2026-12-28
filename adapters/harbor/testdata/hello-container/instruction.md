# Normalize Structured Telemetry Records (`/app/app.py`)

`/app/app.py` implements `summarize_telemetry(lines: list[str]) -> dict[str, object]` and
a CLI entrypoint (`python3 /app/app.py <input.jsonl>`) used inside the container.

Fix the two defects in `/app/app.py`:
1. Malformed or blank lines must be skipped and counted under `"malformed_count"` instead of aborting.
2. Latency values (`"latency_ms"`) must be aggregated per `"route"` as exact rounded averages (2 decimal places) excluding negative numbers (count negative latencies as malformed).

Keep `/app/app.py` executable and dependency-free.
