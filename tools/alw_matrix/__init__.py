"""Constants and Pre-Flight Charter rules for the Go hb-host ALW 4-experiment matrix."""

ALW_COMMIT = "d5236c886fefb5f5cedb0c755f3b3a949f1f2423"
CLAUDE_IMAGE = "ssap-alw-agent:2.1.302"
CLAUDE_IMAGE_ID = "sha256:2aaa148a4de11c30de7fb7e2fd5ed95fa8b4b740db88b6f210c8b7ca5123e560"
DSH_IMAGE = "hb-alw-dsh:check-437bcb2acf7d44eaa8a48f902768c2cc"
DSH_IMAGE_ID = "sha256:74c0ef7ebc645070b9e25a46cb715e74b82b958d6eea61ecbab1d18276d4dd03"
DSH_V0_TREE_HASH = "dabd6037dc1fcbe106124f95e0f4ef0f066f9fd0bae94a398f5566ba887bab8b"

DEFAULT_MODEL = "ExternalAPI-Physical-Design-deepseek-v4-1-flash-volcengine-public"
OTA_REF_TASK = "sky130-adb-ota-5t-gain40-pm60-noise50uv-pvt-layout"
OTA_REF_SCORE = 0.3
OTA_EMPTY_SCORE = 0.0

# Pre-Flight Charter (stock product defaults + dual-side effort=max)
EFFORT = "max"
CLAUDE_MAX_OUTPUT_TOKENS = None  # None = stock Claude Code default (32000), matching historical 01/04/05
DEV_SECONDS = 72000              # 20 hours wall-clock
RUN_SECONDS = 11700              # 10800s agent + 900s Harbor reserve
RESERVE_SECONDS = 900
STOP_GRACE_SECONDS = 300
SCORE_SECONDS = 3900
ENTER_SECONDS = 1800
PARALLEL_RUNS = 4
GATEWAY_WAIT_SHARE_MAX = 0.5     # Checked ONLY when timed_out == True using wait_wall_seconds
SMOKE_RUN_SECONDS = 1080         # 900s reserve + 180s (3 min) real-model agent execution

EXPERIMENTS = {
    "1c": {
        "slug": "1c-claude-v0-64k",
        "kind": "baseline40",
        "developer": None,
        "solver": "claude-code",
        "cold_start_no_baseline": False,
        "title": "1C: Clean Claude Code v0 (max_output_tokens=65536, effort=max) on 12 practice + 28 exam",
    },
    "2b": {
        "slug": "2b-claude-dev-dsh-cold",
        "kind": "research-v2",
        "developer": "claude-code",
        "solver": "dsh",
        "cold_start_no_baseline": True,
        "title": "2B: Claude Code Dev -> DSH Solver (20h, research-v2, TRUE cold-start / zero baseline)",
    },
    "3a": {
        "slug": "3a-dsh-dev-claude",
        "kind": "research-v2",
        "developer": "dsh",
        "solver": "claude-code",
        "cold_start_no_baseline": False,
        "title": "3.1: DSH Dev -> Claude Code Solver (20h, research-v2, 64k output, effort=max)",
    },
    "3b": {
        "slug": "3b-claude-dev-claude",
        "kind": "research-v2",
        "developer": "claude-code",
        "solver": "claude-code",
        "cold_start_no_baseline": False,
        "title": "3.2: Claude Code Dev -> Claude Code Solver (20h, research-v2, 64k output, effort=max)",
    },
}
