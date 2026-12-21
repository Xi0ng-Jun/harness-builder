"""Harbor scoring agent: put the product's outputs in place, then leave it to the verifier.

What is given is what is scored: every declared output location is emptied first, so
an output the product lacks is absent, not whatever the image happened to hold there.
Nothing from the product is executed.
"""
import json
from pathlib import Path, PurePosixPath
import shlex

from harbor.agents.base import BaseAgent
from isolation import audit


class SubmissionAgent(BaseAgent):
    @staticmethod
    def name():
        return 'hb-submission'

    def version(self):
        return None

    async def setup(self, environment):
        self.checked = None
        audit(self.logs_dir, 'score')
        self.checked = environment

    async def run(self, instruction, environment, context):
        if environment is not getattr(self, 'checked', None) or environment is None:
            raise RuntimeError('submission environment not audited')
        # Host-only files, outside the mounted trial logs: the product cannot choose
        # which container paths are written or which host files are uploaded.
        trial = Path(self.logs_dir).resolve().parent
        job = trial.parent
        if not job.name.startswith('hb-score-') or job.parent.name != 'harbor':
            raise ValueError('unexpected scoring trial directory')
        hb = job.parent.parent / 'hb'
        entries = json.loads((hb / 'submission.json').read_bytes())

        async def sh(*argv):
            # Docker must be able to start mkdir after rm removed the image's WORKDIR.
            result = await environment.exec(shlex.join(argv), cwd='/', user='root')
            if result.return_code != 0:
                raise RuntimeError(f'cannot prepare a declared output location: '
                                   f'{argv[0]} {argv[-1]} exited {result.return_code}')

        for remote, rel in entries.items():
            dst = PurePosixPath(remote)
            if not dst.is_absolute() or '..' in dst.parts or len(dst.parts) < 2:
                raise ValueError('invalid submission map')
            await sh('rm', '-rf', '--', remote)
            if rel is None:
                continue
            if rel != remote.lstrip('/'):
                raise ValueError('invalid submission map')
            src = hb / 'inputs' / rel
            if src.is_dir():
                await sh('mkdir', '-p', '--', remote)
                await environment.upload_dir(source_dir=src, target_dir=remote)
            else:
                await sh('mkdir', '-p', '--', str(dst.parent))
                await environment.upload_file(source_path=src, target_path=remote)
        context.metadata = {'restored': sum(rel is not None for rel in entries.values())}
