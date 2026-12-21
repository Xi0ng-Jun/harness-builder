"""Run via tools/test_native_gateway.py with a compiled hb-host."""
import json
import pytest

from harness_builder.gateway import Gateway, GatewayError, ReferenceGateway
from test_gateway import call

pytestmark = pytest.mark.skipif(Gateway is ReferenceGateway, reason='requires the native gateway test driver')


def test_resume_across_engines(stub_model, tmp_path):
    config = dict(upstream_url=stub_model.url, upstream_key=stub_model.key,
                  log_path=tmp_path / 'requests.jsonl')
    with ReferenceGateway(**config) as old:
        key = old.issue('baseline', 'dev', 'stub-solver')
        assert call(old, key)[0] == 200
        receipt = old.close(key)
    with Gateway(**config) as new:
        new.set_pool_caps('dev', {'requests': 2})
        assert new.pool_usage('dev')['total_tokens'] == receipt['total_tokens']
        key = new.issue('developer', 'dev', 'stub-solver')
        assert call(new, key)[0] == 200
        assert call(new, key)[0] == 403
        new.close(key)
        final = new.pool_usage('dev')
        assert final['request_params'] == [{'requests': 2, 'params': {'model': 'stub-solver', 'stream': False}}]
    with ReferenceGateway(**config) as old:
        old.set_pool_caps('dev', {'requests': 2})
        assert old.pool_exceeded('dev') == ['requests 2 >= 2']
        assert old.pool_usage('dev')['total_tokens'] == final['total_tokens']
        assert old.pool_usage('dev')['request_params'] == final['request_params']
    assert len(stub_model.received) == 2


@pytest.mark.parametrize('stream', [False, True])
@pytest.mark.parametrize('path', ['/v1/messages', '/v1/responses', '/v1/chat/completions'])
def test_matching_receipts(stub_model, tmp_path, path, stream):
    def run(cls):
        log = tmp_path / cls.__name__
        with cls(upstream_url=stub_model.url, upstream_key=stub_model.key, log_path=log) as gateway:
            key = gateway.issue('solver', 'dev', 'stub-solver', {'requests': 1})
            data = dict(model='stub-solver', stream=stream, system='private', max_tokens=40,
                        extra=['多语言' * 30], nested={'items': [True, None, 1.25]})
            assert call(gateway, key, path=path, raw_body=json.dumps(data))[0] == 200
            assert call(gateway, key, path=path)[0] == 403
            receipt = gateway.close(key)
        rows = [json.loads(line) for line in log.read_text().splitlines()]
        for row in [receipt, *rows]:
            for k in ('time', 'seconds', 'wait_seconds'):
                row.pop(k, None)
        return receipt, rows
    assert run(ReferenceGateway) == run(Gateway)


def test_gateway_loss_does_not_silently_reset_budget(make_gateway):
    gateway = make_gateway()
    key = gateway.issue('solver', 'dev', 'stub-solver')
    gateway._process.kill()
    gateway._process.wait(timeout=5)
    with pytest.raises(GatewayError):
        gateway.close(key)
    with pytest.raises(GatewayError):
        gateway.pool_usage('dev')


def test_guided_prompt_without_listener_or_experiment_log(stub_model, tmp_path):
    path = tmp_path / 'requests.jsonl'
    stub_model.reply_text = 'echo ' + stub_model.key
    client = Gateway(upstream_url=stub_model.url + '/v1', upstream_key=stub_model.key, log_path=path)
    status, body = client.ask('stub', 'developer', prompt='test prompt')
    assert status == 200 and 'echo ***' in body and stub_model.key not in body
    assert stub_model.received[0]['body']['max_tokens'] == 4096
    assert stub_model.received[0]['body']['messages'][0]['content'] == 'test prompt'
    assert client._process is None and not path.exists()
