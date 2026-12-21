"""Minimal Messages interface, shared by the portable developer and file solver."""
import json
import os
from pathlib import Path
import sys
from urllib.request import Request, urlopen


def ask(system, content):
    payload = dict(model=os.environ['HB_MODEL'], max_tokens=4096, system=system,
                   messages=[dict(role='user', content=content)])
    request = Request(os.environ['HB_MODEL_URL'].rstrip('/') + '/v1/messages',
                      data=json.dumps(payload).encode(), headers={'x-api-key': os.environ['HB_MODEL_KEY'],
                      'anthropic-version': '2023-06-01', 'content-type': 'application/json'})
    with urlopen(request, timeout=600) as response:
        return ''.join(block['text'] for block in json.load(response)['content'] if block['type'] == 'text')


if __name__ == '__main__':
    prompt = sys.stdin.read()
    text = ask(prompt, Path('input.txt').read_text(encoding='utf-8'))
    Path(os.environ['HB_ARTIFACT']).write_text(text, encoding='utf-8')
