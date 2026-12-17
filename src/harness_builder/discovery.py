"""Bounded, names-only inventory for unfamiliar business trees."""
from .project_paths import ConfigError


LABELS = {'answers', 'labels', 'expected', 'references', 'gold', 'ground_truth', 'targets'}
SPLITS = (('dev', 'holdout'), ('practice', 'exam'), ('train', 'test'), ('dev', 'test'),
          ('train', 'holdout'), ('train', 'eval'), ('development', 'reserved'))
EXCLUDED = {'state', 'output', 'task-check', 'scenario', 'private', 'secrets', 'credentials',
            'node_modules', 'venv', '__pycache__', 'dist', 'build', 'archive', 'history', 'deprecated',
            'legacy', 'backup', 'old', 'vendor', 'runtimes', 'runtime', 'wrong', 'tasks', 'cases'}
RESERVED = {'reserved', 'holdout', 'exam', 'test', 'eval', 'blind'}
ANSWERS = LABELS | {'label', 'answer', 'reference', 'target'}


def inspect(root):
    result = dict(scripts=[], tables=[], documents=[], trees=[], truncated=False)
    remaining = 2000

    def visit(folder, depth):
        nonlocal remaining
        children = []
        for p in folder.iterdir():
            if remaining <= 0:
                result['truncated'] = True
                break
            remaining -= 1
            if not p.name.startswith('.') and p.name.isprintable() and not p.is_symlink():
                children.append(p)
        names = {p.name for p in children if p.is_dir()}
        splits = [(a, b) for a, b in SPLITS if {a, b} <= names]
        if depth and splits:
            for a, b in splits:
                result['trees'].append(dict(path=str(folder.relative_to(root)), practice=a, exam=b))
            return  # Case files are never scripts, instructions or operator materials.
        if depth and folder.name.lower() in LABELS:
            return
        for p in sorted(children):
            if p.is_dir():
                if p.name.lower() in EXCLUDED | RESERVED or p.name.lower() in ('dev', 'train', 'practice'):
                    continue
                if depth < 4 and remaining:
                    visit(p, depth + 1)
                else:
                    result['truncated'] = True
            elif p.is_file() and p.stat().st_nlink == 1:
                for key, suffixes in [('scripts', ('.py', '.sh', '.js', '.ts')), ('tables', ('.csv', '.jsonl')),
                                      ('documents', ('.md', '.txt', '.rst'))]:
                    if p.suffix.lower() in suffixes:
                        result[key].append(str(p.relative_to(root)))
    visit(root, 0)
    return result


def allowed_file(root, name, inventory, *, table=False):
    path = root / name
    allowed = inventory['tables'] if table else inventory['scripts'] + inventory['documents']
    if (name not in allowed or not path.is_file() or path.resolve() != path or path.stat().st_nlink != 1
            or (not table and path.stat().st_size > 1024 * 1024)):
        raise ConfigError('Select a listed, unlinked file. Scripts and descriptions must be at most 1 MiB.')
    return path
