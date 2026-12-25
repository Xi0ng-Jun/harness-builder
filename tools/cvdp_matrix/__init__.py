"""Constants, taskset specs, and Pre-Flight Charter rules for Go hb-host CVDP experiments."""
from __future__ import annotations

CVDP_BENCH_REPO = "https://github.com/NVlabs/cvdp_benchmark.git"
CVDP_BENCH_TAG = "v1.2.2"
CVDP_BENCH_COMMIT = "b78edfa428e055dfd9795bb81e8e53792f603588"
CVDP_HF_BASE = "https://huggingface.co/datasets/nvidia/cvdp-benchmark-dataset/resolve/main"

SIM_IMAGE = "nvidia/cvdp-sim:v1.0.0"
CLAUDE_IMAGE = "hb-cvdp-claude:2.1.302"
DSH_IMAGE = "hb-cvdp-dsh:0.2.2-rc.3"
CLAUDE_CODE_NPM = "@anthropic-ai/claude-code@2.1.302"
DSH_NPM = "@deepseek-ai/dsh@0.2.2-rc.3"
DSH_SRI = "S+4oUYVKWuc1SCMMp1mpUa2llxVy0o9gIgp7TDg/Ea7PuvXVkAfnykqSH1/oDXVB+y5VzEm0QIJulo1LIB3qRg=="

DEFAULT_MODEL = "ExternalAPI-Physical-Design-deepseek-v4-1-flash-volcengine-public"

# Pre-Flight Charter (stock product defaults + dual-side effort=max)
EFFORT = "max"
CLAUDE_MAX_OUTPUT_TOKENS = None
STOP_GRACE_SECONDS = 30
GATEWAY_WAIT_SHARE_MAX = 0.5
SMOKE_AGENT_SECONDS = 180

TASKSETS = {
    "cvdp-agentic-oss": {
        "jsonl": "cvdp_v1.1.0_agentic_code_generation_no_commercial.jsonl",
        "sha256": "2007f4311ed731a985a4ed9187479ad2cfc2462bc4013eba0d72a9f35642fdcf",
        "heavy": False,
        "rule": "cvdp-v1.1.0-agentic-oss-pass-at-1",
        "ref_task": "cvdp_agentic_dual_port_memory_0001",
        "ref_relpath": "rtl/dual_port_memory.sv",
        "run_seconds": 660,       # 600s agent + 60s reserve
        "reserve_seconds": 60,
        "score_seconds": 180,
        "enter_seconds": 180,
        "dev_seconds": 14400,     # 4 hours wall-clock
        "parallel_runs": 6,
        "solver_cpus": "2",
        "solver_memory": "4g",
        "verify_cpus": "2",
        "verify_memory": "4g",
        "dev_cpus": 4,
        "dev_memory": "8g",
        "exam_repeats": 3,
    },
    "cvdp-heavy-oss": {
        "jsonl": "cvdp_v1.1.0_agentic_heavy_code_generation_no_commercial.jsonl",
        "sha256": "809916fa3248a4b2597b2a2ac364d3450d24936cad0e25bbe1bf0f1243ad1ea7",
        "heavy": True,
        "rule": "cvdp-v1.1.0-heavy-oss-pass-at-1",
        "ref_task": "cvdp_agentic_heavy_802.11a_0007",
        "ref_relpath": "Hardware/Transmitter/Transmitter.v",
        "run_seconds": 1260,      # 1200s agent + 60s reserve
        "reserve_seconds": 60,
        "score_seconds": 300,
        "enter_seconds": 300,
        "dev_seconds": 18000,     # 5 hours wall-clock
        "parallel_runs": 6,
        "solver_cpus": "2",
        "solver_memory": "6g",
        "verify_cpus": "2",
        "verify_memory": "6g",
        "dev_cpus": 4,
        "dev_memory": "12g",
        "exam_repeats": 3,
    },
}

EXPERIMENTS = {
    "1a": {
        "slug": "1a-dsh-v0",
        "kind": "baseline",
        "developer": None,
        "solver": "dsh",
        "title": "1A: Clean DSH v0 (stock defaults, effort=max) on practice + unseen exam",
    },
    "1c": {
        "slug": "1c-claude-v0",
        "kind": "baseline",
        "developer": None,
        "solver": "claude-code",
        "title": "1C: Clean Claude Code v0 (stock defaults 32k, effort=max) on practice + unseen exam",
    },
    "2a": {
        "slug": "2a-dsh-dev-dsh",
        "kind": "research-v2",
        "developer": "dsh",
        "solver": "dsh",
        "title": "2A: DSH Dev -> DSH Solver (research-v2, stock defaults, zero-baseline cold-start)",
    },
    "2b": {
        "slug": "2b-claude-dev-dsh",
        "kind": "research-v2",
        "developer": "claude-code",
        "solver": "dsh",
        "title": "2B: Claude Code Dev -> DSH Solver (research-v2, stock defaults, zero-baseline cold-start)",
    },
    "3a": {
        "slug": "3a-dsh-dev-claude",
        "kind": "research-v2",
        "developer": "dsh",
        "solver": "claude-code",
        "title": "3A: DSH Dev -> Claude Code Solver (research-v2, stock defaults, zero-baseline cold-start)",
    },
    "3b": {
        "slug": "3b-claude-dev-claude",
        "kind": "research-v2",
        "developer": "claude-code",
        "solver": "claude-code",
        "title": "3B: Claude Code Dev -> Claude Code Solver (research-v2, stock defaults, zero-baseline cold-start)",
    },
}

DUAL_PORT_MEMORY_REF_SV = """\
module dual_port_memory #(
    parameter DATA_WIDTH = 4,
    parameter ADDR_WIDTH = 5
)(
    input clk,
    input we_a,
    input we_b,
    input [ADDR_WIDTH-1:0] addr_a,
    input [ADDR_WIDTH-1:0] addr_b,
    input [DATA_WIDTH-1:0] data_in_a,
    input [DATA_WIDTH-1:0] data_in_b,
    output reg [DATA_WIDTH-1:0] data_out_a,
    output reg [DATA_WIDTH-1:0] data_out_b
);
    reg [DATA_WIDTH-1:0] ram [(2**ADDR_WIDTH)-1:0];

    always @(posedge clk) begin
        if (we_a) begin
            ram[addr_a] <= data_in_a;
            data_out_a <= data_in_a;
        end else begin
            data_out_a <= ram[addr_a];
        end
        if (we_b) begin
            ram[addr_b] <= data_in_b;
            data_out_b <= data_in_b;
        end else begin
            data_out_b <= ram[addr_b];
        end
    end
endmodule
"""
