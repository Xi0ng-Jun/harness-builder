"""Launch the development agent, using the sandbox gateway and public brief."""
import os
from pathlib import Path
import sys

if __package__:
    from .launch import PRODUCT, arguments, model_environment
else:
    from hb_claude import PRODUCT, arguments, model_environment

def develop(argv):
    """Run the development agent in its workspace with the fixed brief on stdin."""
    model = os.environ['HB_MODEL']
    sessions = Path(os.environ['HOME']) / '.claude'
    sessions.mkdir(parents=True, exist_ok=True)
    with open(os.environ['HB_BRIEF'], 'rb') as brief:
        os.dup2(brief.fileno(), 0)
    binary = os.environ.get('HB_DEVELOPER_RUNTIME', PRODUCT) + '/bin/claude'
    os.execve(binary, [binary, *arguments(argv, model, None)], model_environment(model, sessions))


if __name__ == '__main__':
    develop(sys.argv[1:])
