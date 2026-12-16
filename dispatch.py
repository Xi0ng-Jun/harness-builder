import argparse
import json
import os
from pathlib import Path
from urllib.request import Request, urlopen


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--note', type=Path, required=True)
    parser.add_argument('--instructions', type=Path, required=True)
    parser.add_argument('--out', type=Path, required=True)
    args = parser.parse_args()
    body = {
        'model': os.environ['DEPOT_MODEL'],
        'max_tokens': 2048,
        'system': args.instructions.read_text(encoding='utf-8'),
        'messages': [{'role': 'user', 'content': args.note.read_text(encoding='utf-8')}],
    }
    request = Request(os.environ['DEPOT_BASE_URL'].rstrip('/') + '/v1/messages',
                      data=json.dumps(body).encode(), headers={
                          'Content-Type': 'application/json',
                          'anthropic-version': '2023-06-01',
                          'x-api-key': os.environ['DEPOT_KEY'],
                      })
    with urlopen(request, timeout=90) as response:
        blocks = json.load(response)['content']
    text = ''.join(block['text'] for block in blocks if block['type'] == 'text')
    args.out.write_text(text.strip(), encoding='utf-8')


if __name__ == '__main__':
    main()
