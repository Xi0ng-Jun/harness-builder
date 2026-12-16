"""Opt-in: HB_TEST_DSH_NPM=/path/to/@deepseek-ai/dsh pytest tests/dsh_research_smoke.py.

Runs the real pinned DSH in a local sandbox with a deterministic local upstream.
"""
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys

from harness_builder import runtime
from harness_builder.develop import DevSession
from harness_builder.researcher import Researchers
from harness_builder.sandbox import LocalSandbox
import stub_model


def test_real_developer(edit_config, open_stub_state, make_gateway, monkeypatch, tmp_path):
    def turn(handler):
        body = json.loads(handler.rfile.read(int(handler.headers['content-length'])))
        handler._record(body)
        first = len(handler.stub.received) == 1
        block = (dict(type='tool_use', id='hb1', name='bash', input={}) if first
                 else dict(type='text', text=''))
        delta = (dict(type='input_json_delta', partial_json=json.dumps(dict(
            description='Launch a second developer session', command='hb worker --brief job.md --timeout 15')))
            if first else dict(type='text_delta', text='done'))
        message = dict(id='test', type='message', role='assistant', content=[], model=body['model'],
                       stop_reason=None, usage=dict(input_tokens=100, output_tokens=0))
        handler._send(200, sse_events=[dict(type='message_start', message=message),
            dict(type='content_block_start', index=0, content_block=block),
            dict(type='content_block_delta', index=0, delta=delta), dict(type='content_block_stop', index=0),
            dict(type='message_delta', delta=dict(stop_reason='tool_use' if first else 'end_turn'),
                 usage=dict(output_tokens=20)), dict(type='message_stop')])

    monkeypatch.setattr(stub_model._Handler, 'do_POST', turn)
    edit_config(lambda c: c['developer'].update(method='research-v2'))
    edit_config(lambda c: c['limits'].update(dev_seconds=30))
    state = open_stub_state()
    npm = Path(os.environ['HB_TEST_DSH_NPM']).resolve(strict=True)
    adapter = runtime.built_in('dsh')
    product = tmp_path / 'runtime'
    (product / 'bin').mkdir(parents=True)
    binary = product / 'bin/dsh-from-snapshot'
    binary.write_text('#!/bin/sh\nexec ' + shlex.join(['node', str(adapter/'install/run.mjs'), str(npm)]) + ' "$@"\n')
    binary.chmod(0o755)
    gateway = make_gateway()
    dev = DevSession(state, gateway, LocalSandbox(product_runtime=product),
                     command=[sys.executable, '-B', str(adapter/'developer.py'), '--effort', 'max'])
    draft = dev.prepare().workspace / 'researcher'
    (draft.parent/'job.md').write_text('Check the researcher and report back.')
    subprocess.run(['node', adapter/'install/prepare.mjs', '--npm', npm, draft/'product'], check=True)
    agent = draft/'product/packages/core/agent-loop/src/agent.ts'
    agent.write_text(agent.read_text() + '\nprocess.stderr.write("HB_EDITED_SOURCE\\n");\n')
    plugins = draft/'plugins'
    plugins.mkdir()
    (plugins/'test.mjs').write_text('export default function apply() { process.stderr.write("HB_PLUGIN\\n") }')
    (plugins/'cordis.patch.json').write_text('[{"insert":[{"id":"hb-local-test","name":"./test.mjs"}]}]')
    repo = Researchers(state)
    repo.select(repo.save(draft)['version'])
    result = dev.run()
    logs = state.root/'sessions'/result['session']
    err = (logs/'agent.stderr').read_text()
    assert result['agent_result']['exit_code'] == 0, err
    assert 'HB_EDITED_SOURCE' in err and 'HB_PLUGIN' in err, err
    assert result['usage']['requests'] == 3, (logs/'agent.stdout').read_text()[-3000:]
    job, = (draft.parent/'research/workers').iterdir()
    assert json.loads((job/'receipt.json').read_text())['ok'], (job/'stderr').read_text()
    assert 'HB_EDITED_SOURCE' in (job/'stderr').read_text()
    assert result['usage']['request_params'][0]['params']['output_config']['effort'] == 'max'
