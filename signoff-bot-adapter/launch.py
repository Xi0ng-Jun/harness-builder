"""Start signoff-bot for one solver run with fixed settings enforced."""

import json
import os
from pathlib import Path
import sys

PRODUCT = "/opt/hb/product"
FIXED = "/opt/hb/fixed.json"
DEFAULT_MAX_TOKENS = 4096


def validate_settings(settings):
    """Allow only max_output_tokens as a strict positive integer; default to 4096."""
    if not isinstance(settings, dict):
        raise ValueError("fixed settings must be a JSON object")
    unknown = settings.keys() - {"max_output_tokens"}
    if unknown:
        raise ValueError(f"unsupported signoff-bot solver setting(s): {sorted(unknown)}")
    if "max_output_tokens" not in settings:
        return DEFAULT_MAX_TOKENS
    raw = settings["max_output_tokens"]
    if isinstance(raw, bool) or not isinstance(raw, (int, str)):
        raise ValueError("expected a positive integer max_output_tokens")
    text = str(raw)
    if not (text.isascii() and text.isdecimal()):
        raise ValueError("expected a positive integer max_output_tokens")
    value = int(text)
    if value <= 0:
        raise ValueError("expected a positive integer max_output_tokens")
    return value


def launch(fixed, argv):
    """Validate fixed config, read gateway/harness env, and execve signoff-bot."""
    # Any CLI args passed by harness/start are intentionally ignored so the harness
    # cannot override model, gateway credentials, or fixed settings.
    _ = argv
    if not isinstance(fixed, dict):
        raise ValueError("fixed.json must contain a JSON object")
    model = fixed.get("model")
    if not isinstance(model, str) or not model.strip():
        raise ValueError("fixed.json must define a non-empty string 'model'")
    max_tokens = validate_settings(fixed.get("settings", {}))

    base_url = os.environ["HB_MODEL_URL"].strip()
    api_key = os.environ["HB_MODEL_KEY"].strip()
    if not base_url or not api_key:
        raise ValueError("HB_MODEL_URL and HB_MODEL_KEY must be non-empty")

    harness = Path(os.environ.get("HB_HARNESS", "/opt/hb-harness")).resolve(strict=True)
    log_dir = Path(os.environ.get("HB_LOGS", "/logs/agent/hb")) / "signoff-bot"
    log_dir.mkdir(parents=True, exist_ok=True)

    binary = PRODUCT + "/bin/signoff-bot"
    cmd = [
        binary,
        "--model",
        model,
        "--base-url",
        base_url,
        "--api-key",
        api_key,
        "--max-tokens",
        str(max_tokens),
        "--config-dir",
        str(harness),
        "--workdir",
        os.getcwd(),
        "--log-dir",
        str(log_dir),
    ]
    os.execve(binary, cmd, dict(os.environ))


def main():
    fixed_path = os.environ.get("_HB_FIXED_OVERRIDE") or FIXED
    fixed = json.loads(Path(fixed_path).read_bytes())
    launch(fixed, sys.argv[1:])


if __name__ == "__main__":
    main()
