import argparse
import json
from pathlib import Path
import re


WEIGHTS = {'sku': 2, 'units': 5, 'depart': 3}


def unique(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ValueError('Duplicate field')
    return obj


def load(path):
    row = json.loads(path.read_text(encoding='utf-8'), object_pairs_hook=unique)
    if not (isinstance(row, dict) and row.keys() == WEIGHTS.keys()
            and isinstance(row['sku'], str) and re.fullmatch('[A-Z]-[0-9]{3}', row['sku'])
            and type(row['units']) is int and row['units'] > 0
            and isinstance(row['depart'], str) and re.fullmatch('(?:[01][0-9]|2[0-3]):[0-5][0-9]', row['depart'])):
        raise ValueError('Invalid slip')
    return row


def quality(expected, actual):
    signed = load(expected)
    try:
        slip = load(actual)
    except (OSError, ValueError, RecursionError):
        return 0
    return sum(weight for k, weight in WEIGHTS.items() if signed[k] == slip[k]) / 10


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--actual', type=Path, required=True)
    parser.add_argument('--expected', type=Path, required=True)
    args = parser.parse_args()
    print(json.dumps({'quality': quality(args.expected, args.actual)}))
