"""Start Claude Code for one solver run, with the researcher's fixed settings applied last.

The harness's ``start`` passes its own arguments here (a system prompt, a settings file,
and so on). The model, the permission mode, the output format and the fixed settings
are not its to choose: such arguments are dropped and the fixed values given instead.
The task comes on stdin. Claude Code's event stream goes to stdout, which the run keeps,
and its session files go under the run's log folder.
"""
import json
import os
from pathlib import Path
import sys

PRODUCT = '/opt/hb/product'  # the read-only runtime folder; the program is bin/claude in it
FIXED = '/opt/hb/fixed.json'  # read-only; not taken from the environment, which start controls
OURS = ('--model', '--effort', '--permission-mode', '--output-format', '--input-format',
        '--fallback-model')
# Every place Claude Code takes a model name from, so that background and sub-agent
# calls use the one model this run is allowed.
MODEL_SLOTS = ('ANTHROPIC_MODEL', 'ANTHROPIC_SMALL_FAST_MODEL', 'ANTHROPIC_DEFAULT_HAIKU_MODEL',
               'ANTHROPIC_DEFAULT_SONNET_MODEL', 'ANTHROPIC_DEFAULT_OPUS_MODEL',
               'CLAUDE_CODE_SUBAGENT_MODEL', 'CLAUDE_CODE_AUTO_MODE_MODEL',
               'CLAUDE_CODE_BG_CLASSIFIER_MODEL')
FIXED_ENV = {'DISABLE_NON_ESSENTIAL_MODEL_CALLS': '1', 'CLAUDE_CODE_TWO_STAGE_CLASSIFIER': 'false',
             'CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC': '1', 'API_TIMEOUT_MS': '3000000',
             'IS_SANDBOX': '1'}  # IS_SANDBOX: lets root run without permission prompts


def arguments(argv, model, effort):
    """The harness's arguments without the ones that are ours, then ours."""
    kept, skip = [], False
    for arg in argv:
        if skip:
            skip = False
        elif arg in OURS:
            skip = True
        elif not arg.startswith(tuple(name + '=' for name in OURS)):
            kept.append(arg)
    ours = ['--print', '--verbose', '--output-format', 'stream-json', '--model', model,
            '--permission-mode', 'bypassPermissions']
    return kept + ours + (['--effort', effort] if effort else [])


def model_environment(model, sessions):
    env = dict(os.environ)
    env.pop('ANTHROPIC_AUTH_TOKEN', None)
    env.update(dict.fromkeys(MODEL_SLOTS, model), **FIXED_ENV,
               ANTHROPIC_BASE_URL=os.environ['HB_MODEL_URL'],
               ANTHROPIC_API_KEY=os.environ['HB_MODEL_KEY'], CLAUDE_CONFIG_DIR=str(sessions))
    return env


def launch(fixed, argv):
    settings = fixed['settings']
    if settings.keys() - {'reasoning_effort', 'max_output_tokens'}:
        raise ValueError('unsupported Claude Code solver setting')
    effort = settings.get('reasoning_effort')
    if effort is not None and effort not in ('low', 'medium', 'high', 'max'):
        raise ValueError('unsupported Claude Code reasoning effort')
    cap = settings.get('max_output_tokens')
    if cap is not None and not (str(cap).isascii() and str(cap).isdecimal() and int(cap) > 0):
        raise ValueError('expected a positive max_output_tokens')
    sessions = Path(os.environ.get('HB_LOGS', '/logs/agent/hb')) / 'claude-config'
    sessions.mkdir(parents=True, exist_ok=True)
    env = model_environment(fixed['model'], sessions)
    if effort is not None:
        env['CLAUDE_CODE_EFFORT_LEVEL'] = effort
    if cap is not None:
        env['CLAUDE_CODE_MAX_OUTPUT_TOKENS'] = str(cap)
    binary = PRODUCT + '/bin/' + 'claude'
    os.execve(binary, [binary, *arguments(argv, fixed['model'], effort)], env)


if __name__ == '__main__':
    launch(json.loads(Path(FIXED).read_bytes()), sys.argv[1:])
