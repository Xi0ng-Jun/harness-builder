"""Launch DSH as the development agent, using the sandbox gateway and public brief."""
import os
from pathlib import Path
import sys

if __package__:
    from .launch import PRODUCT, environment, route
else:
    from launch import PRODUCT, environment, route


def develop(argv):
    """Run DSH in its workspace with the fixed brief on stdin."""
    if not argv:
        effort = None
    elif len(argv) == 2 and argv[0] == '--effort' and argv[1] in ('high', 'max'):
        effort = argv[1]
    else:
        raise SystemExit('dsh developer supports only no arguments or --effort high|max')
    base = os.environ['HB_MODEL_URL']
    model = os.environ['HB_MODEL']
    _ = os.environ['HB_MODEL_KEY']
    home = Path(os.environ['HOME']) / '.dsh'
    home.mkdir(parents=True, exist_ok=True)
    overlay = route(home, base, model, effort)
    with open(os.environ['HB_BRIEF'], 'rb') as brief:
        os.dup2(brief.fileno(), 0)
    binary = os.environ.get('HB_DEVELOPER_RUNTIME', PRODUCT) + '/bin/dsh'
    os.execve(binary, [binary, 'headless', '--patch', str(overlay), '--json',
                       '--permission-mode', 'danger-full-access', '--approval-policy', 'never', '-'],
              environment(home, base))


if __name__ == '__main__':
    develop(sys.argv[1:])
