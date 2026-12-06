"""Harbor agent for tasks check --run only: start python3 and the product in the task image."""
import json
from pathlib import Path, PurePosixPath
import shlex

from harbor.agents.base import BaseAgent

if __package__:
    from .isolation import audit
else:
    from isolation import audit


class VersionAgent(BaseAgent):
    @staticmethod
    def name():
        return 'hb-version'

    def version(self):
        return '1'

    async def setup(self, environment):
        self.checked = None
        audit(self.logs_dir, 'version')
        self.checked = environment

    async def run(self, instruction, environment, context):
        if environment is None or environment is not getattr(self, 'checked', None):
            raise RuntimeError('version environment not audited')
        desc = Path(__file__).with_name('product.json')
        argv = json.loads(desc.read_bytes())['version_command']
        if not isinstance(argv, list) or not argv or not all(isinstance(a, str) and '\0' not in a for a in argv):
            raise ValueError('invalid version command')
        binary = PurePosixPath(argv[0])
        if PurePosixPath('/opt/hb/product') not in binary.parents or '..' in binary.parts:
            raise ValueError('version executable must be in the mounted product')
        # Harbor scopes default_user to task.config.agent.user. Verify the effective
        # UID as seen by Python; when unset, leave the image's default USER alone.
        user = environment.default_user
        script = ('import os,pwd,sys; u=sys.argv[1].partition(":")[0]; uid=os.geteuid(); '
                  'expected=uid if not u else int(u) if u.isdecimal() else pwd.getpwnam(u).pw_uid; '
                  'print("hb-python-ok"); sys.exit(uid != expected)')
        python = ['python3', '-I', '-B', '-c', script, '' if user is None else str(user)]
        result = await environment.exec('exec ' + shlex.join(python), timeout_sec=30)
        if result.return_code != 0 or (result.stdout or '').strip() != 'hb-python-ok':
            raise RuntimeError(f'python3 in the task image did not start, or not as user {user!r} '
                               f'(status {result.return_code}): {_said(result) or "no output"}')
        result = await environment.exec('exec ' + shlex.join(argv), timeout_sec=30)
        if result.return_code != 0 or not _said(result):
            raise RuntimeError(f'{shlex.join(argv)} exited with status {result.return_code}: '
                               f'{_said(result) or "no output"}')
        # Host agent metadata, not a receipt in the container-writable logs.
        context.metadata = {'python3': True, 'version_command': True, 'user': user,
                            'version': _said(result)}


def _said(result):
    return ((result.stdout or '') + (result.stderr or '')).strip()[-500:]
