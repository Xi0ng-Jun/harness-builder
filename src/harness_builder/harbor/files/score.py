"""Score only declared artifacts with the task's native Harbor verifier."""
from contextlib import nullcontext
import os
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
from uuid import uuid4

if __package__:
    from .job import cleanup_job, configure_job, dump, invoke, outputs, task_config
    from .outcome import publish
    from .submission import snapshot
else:
    from job import cleanup_job, configure_job, dump, invoke, outputs, task_config
    from outcome import publish
    from submission import snapshot


def main():
    site, task, spec = task_config()
    product = Path(os.environ['HB_PRODUCT']).absolute()
    out = Path(os.environ['HB_OUT']).absolute()
    private = os.environ.get('HB_PRIVATE_SCORE')
    with (nullcontext(private) if private is not None else TemporaryDirectory()) as directory:
        root = Path(directory)
        for path in (root, product, out):
            if path != path.resolve(strict=True) or not path.is_dir():
                raise ValueError('expected real absolute score directories')
        if any(root.iterdir()) or any(out.iterdir()) or any(
            a.is_relative_to(b) or b.is_relative_to(a) for a, b in ((root, product), (root, out), (product, out))
        ):
            raise ValueError('private and public output must be fresh and separate from the product')
        hb = root / 'hb'; hb.mkdir(mode=0o700)
        entries, extra = outputs(site, spec)
        dump(hb / 'submission.json', snapshot(product, hb / 'inputs', entries))
        name = 'hb-score-' + uuid4().hex
        cfg = configure_job(site, task, root, name, {'import_path': 'score_agent:SubmissionAgent'},
                            spec.get('environment', {}), [], verify=True, artifacts=extra)
        with (root / 'harbor.log').open('xb') as log, cleanup_job(name):
            rc = invoke(site, cfg, stdout=log, stderr=log).returncode
        if rc:
            raise ValueError('Harbor scoring job failed')
        job = root / 'harbor' / name
        if job != job.resolve(strict=True):
            raise ValueError('unexpected scoring job directory')
        trial, = [d for d in job.iterdir() if d.is_dir() and not d.is_symlink()]
        publish(trial, out, reward_key=site.get('reward_key', 'reward'),
                public_files=site.get('public_verifier_files', []))
    return 0


if __name__ == '__main__':
    try:
        sys.exit(main())
    except Exception:
        # Public score.stderr is visible to the developer. Do not copy private
        # filenames, result contents, or Harbor exception details into it; the
        # researcher finds them in the private folder.
        private = os.environ.get('HB_PRIVATE_SCORE')
        if private:
            import traceback
            try:
                (Path(private) / 'error.txt').write_text(traceback.format_exc())
            except OSError:
                pass
        sys.exit('scoring did not complete; inspect the private scoring directory')
