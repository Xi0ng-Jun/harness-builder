"""Explicit row-wise projections. Never publish whole input tables as public material."""
import csv
from hashlib import sha256
import json
from pathlib import Path

from . import discovery, project
from .project_paths import ConfigError


def case_id(value):
    if not isinstance(value, (str, int)) or isinstance(value, bool) or not str(value).strip():
        raise ConfigError('Each case needs a nonempty text or integer identifier.')
    value = str(value)
    if project.IDENTIFIER.fullmatch(value):
        return value
    return 'case-' + sha256(value.encode()).hexdigest()[:16]


def _object(items):
    if len(dict(items)) != len(items):
        raise ValueError('repeated key')
    return dict(items)


def _rows(source):
    try:
        with source.open(encoding='utf-8-sig', newline='') as stream:
            if source.suffix.lower() == '.csv':
                reader = csv.DictReader(stream, strict=True)
                fields = reader.fieldnames
                if not fields or len(fields) != len(set(fields)):
                    raise ValueError('ambiguous header')
                yield from reader
            elif source.suffix.lower() == '.jsonl':
                for line in stream:
                    yield json.loads(line, object_pairs_hook=_object)
            else:
                raise ConfigError('Choose a UTF-8 CSV or JSONL file.')
    except (csv.Error, ValueError) as e:
        raise ConfigError('Invalid table; check encoding, row syntax and unique field names.') from e


def columns(source):
    """Only expose field names from an authorized header or JSON object, never values."""
    try:
        with source.open(encoding='utf-8-sig', newline='') as stream:
            line = stream.readline(65537)
        if len(line) > 65536:
            raise ValueError
        if source.suffix.lower() == '.csv':
            fields = next(csv.reader([line], strict=True))
        else:
            row = json.loads(line, object_pairs_hook=_object)
            fields = list(row) if isinstance(row, dict) else []
        if not fields or len(fields) != len(set(fields)) or not all(f.isidentifier() for f in fields):
            raise ValueError
        return fields
    except (ValueError, csv.Error, StopIteration, RecursionError):
        raise ConfigError('Expected a header or JSON object with unique field names. Confirm the schema manually.') from None


def _text(value):
    if value is None or isinstance(value, str) and not value.strip():
        raise ConfigError('Missing input or label in a row.')
    if isinstance(value, str):
        return value
    try:
        return json.dumps(value, ensure_ascii=False, allow_nan=False)
    except ValueError:
        raise ConfigError('Invalid input or label value.') from None


def read(root, source, spec):
    from .simple import _path
    project._table(spec, 'table', {'input': str, 'label': str, 'id': str, 'split': str, 'practice': str,
                                   'exam': str, 'per_case': bool}, {'reserved': str})
    if not spec['per_case']:
        raise ConfigError('METRIC_SCOPE_REQUIRED: only use --per-case for independently graded rows. '
                          'Preserve batch metrics in a dedicated adapter.')
    if any(spec[k].casefold() in discovery.ANSWERS for k in ('input', 'id')):
        raise ConfigError('Do not map an answer field to public input or case ID.')
    if (spec['practice'].casefold() in discovery.RESERVED or
            'reserved' in spec and Path(source).stem.casefold() in discovery.RESERVED):
        raise ConfigError('SPLIT_REQUIRED: do not map a reserved split to practice.')
    keys = [spec['input'], spec['label'], spec['id']]
    if 'reserved' not in spec:
        keys.append(spec['split'])
    if len(set(keys)) != len(keys) or spec['practice'] == spec['exam']:
        raise ConfigError('Use distinct columns and split names.')
    sources = [_path(root, source, directory=False)]
    if 'reserved' in spec:
        sources.append(_path(root, spec['reserved'], directory=False))
    rows = {}
    split = {'practice': [], 'exam': []}
    for index, file in enumerate(sources):
        for n, item in enumerate(_rows(file), 1):
            if not isinstance(item, dict) or None in item or any(item.get(k) is None for k in keys):
                raise ConfigError(f'Row {n} must contain distinct fields {keys}.')
            tid = case_id(item[spec['id']])
            if tid in rows:
                raise ConfigError(f'Duplicate row ID: {tid}.')
            side = ('practice', 'exam')[index]
            if len(sources) == 1:
                side = {spec['practice']: 'practice', spec['exam']: 'exam'}.get(str(item[spec['split']]))
                if not side:
                    raise ConfigError(f'SPLIT_REQUIRED: row {n} has an unassigned split. Do not drop or guess groups.')
            split[side].append(tid)
            rows[tid] = (_text(item[spec['input']]), _text(item[spec['label']]))
    if not split['practice'] or not split['exam'] and len(split['practice']) != 1:
        raise ConfigError('SPLIT_REQUIRED: supply both groups, or one public trial row.')
    return split, rows, sources


def discover(root, ns):
    spec = {'input': ns.input_field, 'label': ns.label_field, 'id': ns.id_field, 'split': ns.split_field,
            'practice': ns.practice_value, 'exam': ns.exam_value, 'per_case': ns.per_case}
    if ns.reserved_table:
        spec['reserved'] = ns.reserved_table
    split, _, _ = read(root, ns.table, spec)
    return dict(path=ns.table, table=spec, **split)
