import json
import os
from pathlib import Path
import sys
from urllib.request import Request, urlopen


def main(prompt, ticket, output):
    body = {'model': os.environ['SUPPORT_MODEL'], 'max_tokens': 1024,
            'system': prompt.read_text(encoding='utf-8'),
            'messages': [{'role': 'user', 'content': ticket.read_text(encoding='utf-8')}]}
    req = Request(os.environ['SUPPORT_BASE_URL'].rstrip('/') + '/v1/messages',
                  data=json.dumps(body).encode(), headers={'x-api-key': os.environ['SUPPORT_KEY'],
                  'anthropic-version': '2023-06-01', 'Content-Type': 'application/json'})
    with urlopen(req, timeout=55) as response:
        blocks = json.load(response)['content']
    text = ''.join(b['text'] for b in blocks if b['type'] == 'text')
    output.write_text(text.strip(), encoding='utf-8')


if __name__ == '__main__':
    main(*map(Path, sys.argv[1:]))
