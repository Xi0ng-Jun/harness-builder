"""Versioned developer work, separate from anything the solver can receive."""
from __future__ import annotations

import os
from pathlib import Path

from . import evidence
from .experience import ExperienceRepo, review
from .harness_repo import HarnessError, HarnessRepo


class Researchers(HarnessRepo):
    prefix = 'r'
    saved_event = 'researcher_saved'
    restored_event = 'researcher_restored'

    def __init__(self, state):
        super().__init__(state.root / 'researcher', state.ledger)

    def active(self):
        selected = self.ledger.last('researcher_selected')
        return selected['data']['version'] if selected else 'r0'

    @staticmethod
    def validate(folder):
        if (not folder.is_dir() or folder.is_symlink() or
                any(p.is_symlink() for p in folder.rglob('*'))):
            raise HarnessError('Use a researcher directory without links')
        start = folder / 'start'
        if start.exists() and not (start.is_file() and os.access(start, os.X_OK)):
            raise HarnessError('Custom researcher start must be executable')
        guide = folder / 'GUIDE.md'
        if guide.exists() and (not guide.is_file() or guide.stat().st_size > 32768):
            raise HarnessError('Use a short GUIDE.md (<=32 KiB); keep details in separate files')
        if guide.exists():
            try:
                guide.read_text(encoding='utf-8')
            except UnicodeError as exc:
                raise HarnessError('GUIDE.md must be UTF-8') from exc

    def checked(self, version):
        if not isinstance(version, str) or not self.verify(version):
            raise HarnessError('Invalid researcher snapshot')
        meta = self.get(version)
        if not any(e['data'] == meta for e in self.ledger.entries(self.saved_event)):
            raise HarnessError('Unrecorded researcher snapshot')
        self.validate(self.path(version))
        return meta

    def select(self, version, reason='requested'):
        meta = self.checked(version)
        return self.ledger.append('researcher_selected', version=version, hash=meta['hash'],
                                  reason=reason, previous=self.active())['data']

    def operate(self, args, workspace: Path):
        action, version = args.get('action'), args.get('version')
        if action == 'list':
            entries = self.ledger.entries()
            return dict(selected=self.active(), versions=self.versions(),
                        reviews=[dict(e['data'], record=e['seq']) for e in reversed(entries)
                                 if e['kind'] == 'experience_reviewed'][:20],
                        experience=[e['data'] for e in entries if e['kind'] == ExperienceRepo.saved_event])
        if action == 'share':
            return ExperienceRepo(self.root.parent / 'knowledge', self.ledger).share(workspace, args)
        if action == 'review':
            return review(self.root.parent, self.ledger, args)
        if action == 'save':
            folder = workspace / 'researcher'
            self.validate(folder)
            return self.checked(self.save(folder)['version'])
        if action == 'use':
            return self.select(version)
        if action == 'restore':
            self.checked(version)
            if not isinstance(args.get('to'), str):
                raise HarnessError('Use --to with a new workspace path')
            return self.restore(version, workspace, args['to'])
        if action == 'diff':
            paths = [self.path(self.checked(args.get(k))['version']) for k in ('left', 'right')]
            return evidence.diff(*paths)
        raise HarnessError('Unknown researcher action')
