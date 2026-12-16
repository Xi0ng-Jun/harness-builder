# Your own development environment

The editable draft is `$HB_WORKSPACE/researcher`. It is separate from the
solver in `$HB_WORKSPACE/harness`. Put reusable methods in GUIDE.md (UTF-8,
<=32 KiB), code and skills under the draft. Store logs and temporary data
outside. No links or credentials in snapshots. `hb researcher save` returns an
immutable rN, without activating it. `hb researcher list`, `hb researcher diff r0 r1`,
`hb researcher restore r1 --to candidates/dev-copy` inspect or copy versions.
The draft persists and is never overwritten on switch. Move any edits you intend
to save back into the draft. r0 is the unmodified developer.

`hb worker --brief FILE [--researcher draft|rN] [--timeout SECONDS]` starts a new
instance synchronously inside your sandbox, using the active revision by default.
Use subprocesses for parallel jobs, for example (Python):

    jobs = [subprocess.Popen(['hb','worker','--brief',p], stdout=subprocess.PIPE)
            for p in ['investigate.md', 'review.md']]
    receipts = [json.loads(job.communicate()[0]) for job in jobs]

Each job has its own cwd, HOME, brief, stdout, stderr and optional result.md in
the returned directory. Check both the receipt and findings. Coordinate writes:
jobs share your permissions, files, time, gateway and model, not separate security
boundaries. Keep concurrency within available resources. Join before exit.
Use `hb worker` for delegation from shell tools. The sandbox launcher starts
each worker with the same model route; no key is needed by the shell tool.
Custom start programs receive HB_MODEL_URL, HB_MODEL_KEY and HB_MODEL. Use
the configured product's protocol. Never print or persist keys.

Optional executable `start` is invoked inside the sandbox with HB_BRIEF pointing
to the assignment, HB_RESEARCHER to the selected revision, HB_WORKSPACE to the
shared workspace and HB_BIN to trusted commands. `exec hb-base` runs the original
developer adapter with this assignment; do not recursively call your own start.
DSH: put source under researcher/product/ (copy the complete stock tree from
the DSH runtime's source/ when provided, or $HB_VERSIONS/v0/product for matching
DSH snapshots). A partial source tree cannot load. Plugins: plugins/cordis.patch.json
under researcher/ contains a list of insert patches; see $HB_BIN/developer/launch.py
for the accepted schema. The gateway route is applied last.

Test in a worker before switching. `hb researcher use rN` selects the next main
session. Leave a short handoff and exit without final solver nomination. The next
session receives the selected guide, launch changes and fresh ledger summary.
If a modified entry fails or makes no model calls, the host can return to r0.
Review and selectively import previous research materials, never assume they
are still correct. Solver delivery never includes the researcher automatically.
