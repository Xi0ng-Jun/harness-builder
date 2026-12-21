"""Developer-selected research artifacts. Never executed or selected by the host."""
from __future__ import annotations

import json
from pathlib import Path
import stat
from tempfile import TemporaryDirectory

from .harness_repo import HarnessError, HarnessRepo, tree_hash
from .ledger import Ledger


def _text(args, key, limit=500):
    value = args.get(key)
    if not isinstance(value, str) or not value.strip() or len(value) > limit or '\0' in value:
        raise HarnessError(f'Provide {key} (1..{limit} characters)')
    return value.strip()


def _sources(entries, ids):
    if (not isinstance(ids, list) or not 1 <= len(ids) <= 16 or not all(isinstance(i, str) for i in ids)
            or len(set(ids)) != len(ids)):
        raise HarnessError('Use --from with 1..16 distinct practice IDs')
    wanted, found = set(ids), {}
    practice = set(next(e['data']['split']['practice'] for e in entries if e['kind'] == 'split_locked'))
    for event in entries:
        kind = {'run_finished': 'run', 'score_finished': 'score', 'enter_finished': 'enter'}.get(event['kind'])
        data = event['data']
        if (not kind or data.get('area') != 'dev' or data.get('task') not in practice
                or kind == 'run' and data.get('pool') not in ('dev', 'baseline')):
            continue
        ident = data[kind]
        if ident not in wanted:
            continue
        ref = dict(id=ident, record=event['seq'], task=data['task'], kind=kind)
        if kind == 'run':
            ref.update(version=data['version'], verdict=data['invalid']['verdict'],
                       shortened=data.get('shortened'), score=data.get('score'))
        result = data.get('enter_result' if kind == 'enter' else 'score_result')
        if result:
            ref.update(exit_code=result['exit_code'], timed_out=result['timed_out'])
        if 'prediction' in data:
            ref['outcome'] = data['prediction']['outcome']
        found[ident] = ref
    if wanted != found.keys():
        raise HarnessError('Cite completed practice runs, scores or environment commands only')
    return [found[i] for i in ids]


def review(root, ledger, args):
    """A developer's assessment, not an automatic judgment or a change to inherited files."""
    if set(args) - {'action', 'material', 'decision', 'why', 'sources'}:
        raise HarnessError('Unexpected review arguments')
    decision = args.get('decision')
    if decision not in ('use', 'adapt', 'set-aside', 'unsure'):
        raise HarnessError('Choose use, adapt, set-aside or unsure')
    entries = ledger.entries()
    item = next((e['data'] for e in entries if e['kind'] == 'material_added'
                 and e['data']['material'] == args.get('material')), None)
    if not item:
        raise HarnessError('Choose an existing material folder from hb status')
    folder = root / 'materials' / item['material']
    if folder.is_symlink() or not folder.is_dir() or tree_hash(folder) != item['hash']:
        raise HarnessError('The registered material has changed')
    sources = _sources(entries, args['sources']) if 'sources' in args else []
    entry = ledger.append('experience_reviewed', material=item['material'], hash=item['hash'],
                          decision=decision, why=_text(args, 'why'), sources=sources)
    return dict(entry['data'], record=entry['seq'])


def inventory(folder: Path) -> list[dict]:
    if folder.is_symlink() or not folder.is_dir():
        raise HarnessError('Use an experience directory without links')
    files = []
    for path in sorted(folder.rglob('*')):
        if path.name in ('.git', '__pycache__', '.env'):
            raise HarnessError(f'Exclude {path.name} from experience')
        info = path.lstat()
        if stat.S_ISDIR(info.st_mode):
            continue
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise HarnessError('Experience must contain only ordinary files without links')
        files.append(dict(path=path.relative_to(folder).as_posix(), bytes=info.st_size,
                          executable=bool(info.st_mode & 0o111)))
    if not files:
        raise HarnessError('Empty experience directory')
    return files


class ExperienceRepo(HarnessRepo):
    prefix = 'e'
    saved_event = 'experience_saved'

    def share(self, workspace: Path, args=None):
        args = args or {}
        if set(args) - {'action', 'note', 'scope', 'recheck', 'sources'}:
            raise HarnessError('Unexpected sharing arguments')
        refs = _sources(self.ledger.entries(), args['sources']) if 'sources' in args else []
        if {'note', 'scope', 'recheck'} & args.keys():
            if not refs:
                raise HarnessError('For a standalone note provide --note, --scope, --recheck and --from')
            text = (f"# Observation\n\n{_text(args, 'note', 1800)}\n\n"
                    f"## Scope\n\n{_text(args, 'scope')}\n\n## Recheck when\n\n{_text(args, 'recheck')}\n")
            with TemporaryDirectory(dir=self.root) as tmp:
                (Path(tmp) / 'GUIDE.md').write_text(text, encoding='utf-8')
                meta = self.save(tmp)
        else:
            draft = workspace / 'experience'
            inventory(draft)
            meta = self.save(draft)
        # Recheck the actual copy, including when save reused a previous version.
        inspect(self.root.parent, meta['version'])
        # Same text may be backed by different observations. Never export their IDs with it.
        if refs:
            citation = dict(version=meta['version'], hash=meta['hash'], sources=refs)
            with self._locked():
                if not any(e['data'] == citation for e in self.ledger.entries('experience_cited')):
                    self.ledger.append('experience_cited', **citation)
        return meta


def _history(root: Path):
    folder = root / 'ledger'
    if (folder.is_symlink() or any(not p.is_file() or p.is_symlink() for p in
                                   (folder / 'ledger.jsonl', folder / 'head.json', folder / 'lock'))):
        raise HarnessError('No experiment history here')
    return Ledger(folder).verified_entries()


def recorded_snapshot(folder, repo, history=None):
    """Read a recorded snapshot without opening a writable repository at the source."""
    version = folder.name
    if not version.startswith(repo.prefix) or not version[1:].isdigit():
        raise HarnessError(f'Invalid snapshot name {version!r}')
    if history is None:
        history = _history(folder.parents[2])
    entry = next((e for e in history if e['kind'] == repo.saved_event and e['data']['version'] == version), None)
    if not entry:
        raise HarnessError(f'No recorded snapshot {version!r}')
    metadata = folder.with_suffix('.json')
    if folder.resolve() != folder or metadata.is_symlink() or not metadata.is_file():
        raise HarnessError('Expected a recorded snapshot without links')
    try:
        meta = json.loads(metadata.read_bytes())
    except (ValueError, OSError) as exc:
        raise HarnessError('Invalid snapshot metadata') from exc
    files = inventory(folder)
    if meta != entry['data'] or tree_hash(folder) != meta['hash']:
        raise HarnessError(f'Snapshot {version} differs from its ledger record')
    return dict(meta, directory=str(folder), files=files, record=entry['hash'])


def inspect(root: Path, version: str | None = None) -> dict:
    """Read the ledger, not the mutable draft or an implicit latest version."""
    history = _history(root)
    if version is None:
        entries = [e for e in history if e['kind'] == ExperienceRepo.saved_event]
        return {'versions': [e['data'] for e in entries], 'next_action': 'review_experience' if entries else 'none'}
    if not version.startswith('e') or not version[1:].isdigit():
        raise HarnessError(f'No recorded experience {version!r}')
    meta = recorded_snapshot(root / 'knowledge/versions' / version, ExperienceRepo, history)
    citations = [dict(record=e['seq'], sources=e['data']['sources']) for e in history
                 if e['kind'] == 'experience_cited' and e['data']['version'] == version
                 and e['data']['hash'] == meta['hash']]
    return dict(meta, citations=citations, next_action='review_files')


def source_info(folder: Path) -> dict:
    """Keep provenance on the host; an ordinary reviewed folder is also valid."""
    if folder.is_symlink():
        raise HarnessError('Experience cannot be a link')
    path = folder.resolve()
    if path.parent.name == 'versions' and path.parent.parent.name == 'knowledge':
        detail = inspect(path.parents[2], path.name)
        return {k: detail[k] for k in ('hash', 'version', 'record')}
    inventory(folder)
    return {'hash': tree_hash(folder)}
