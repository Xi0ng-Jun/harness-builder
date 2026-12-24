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
developer instance synchronously with the configured developer product and the
active revision by default. Use subprocesses for parallel jobs, for example (Python):

    jobs = [subprocess.Popen(['hb','worker','--brief',p], stdout=subprocess.PIPE)
            for p in ['investigate.md', 'review.md']]
    receipts = [json.loads(job.communicate()[0]) for job in jobs]

Each job has its own cwd, HOME, brief, stdout, stderr and optional result.md in
the returned directory. Check both the receipt and findings. Coordinate writes:
jobs share your permissions, files, time, gateway and model, not separate security
boundaries. Workers may use the sandbox tools but cannot nominate, switch the
active researcher or share experience. Keep concurrency within available
resources. Join before exit. Use `hb worker` for delegation from shell tools.
The sandbox launcher starts each worker with the same model route; no key is
needed by the shell tool. Custom start programs receive HB_MODEL_URL,
HB_MODEL_KEY and HB_MODEL. Use the configured product's protocol. Never print
or persist keys.

Optional executable `start` is invoked inside the sandbox with HB_BRIEF pointing
to the assignment, HB_RESEARCHER to the selected revision, HB_WORKSPACE to the
shared workspace and HB_BIN to trusted commands. `exec hb-base` runs the original
developer adapter with this assignment; do not recursively call your own start.
The selected revision applies to every developer product: Claude Code reads
`.claude/` (merged into its config directory), `skills/`, `CLAUDE.md` (appended
to the system prompt) and `settings.json`; Codex reads `codex-home/` (merged
into its home); DSH reads `product/` and `plugins/cordis.patch.json`.
DSH: put source under researcher/product/ (copy the complete stock tree from
the DSH runtime's source/ when provided, or $HB_VERSIONS/v0/product for matching
DSH snapshots). A partial source tree cannot load. Plugins: plugins/cordis.patch.json
under researcher/ contains a list of insert patches; each row names a unique
`hb-local-...` id, a `./name.mjs` plugin file under plugins/ and optional config.
The gateway route is applied last.

Test in a worker before switching. `hb researcher use rN` selects the next main
session. Leave a short handoff and exit without final solver nomination. The next
session receives the selected guide, launch changes and fresh ledger summary.
If a modified entry fails or makes no model calls, the host can return to r0.
Review and selectively import previous research materials, never assume they
are still correct. Solver delivery never includes the researcher automatically.

## Across projects (optional)

`hb researcher share` snapshots only `$HB_WORKSPACE/experience/` as e0, e1, ...
for review, even if you never switch from r0. Create that directory yourself.
Choose the format: a diagnostic program, a note on when a method failed, a
small example, or anything else useful without this conversation. Explain
what evidence supports it and where it might not apply. Omit private data,
task solutions, whole workspaces, links, caches and secrets. Identical content
reuses the same ID. See `hb researcher list`. Sharing neither ends development
nor activates anything. Only the operator can supply a snapshot to a later run.

When prior work is present in `$HB_MATERIALS/*-experience/`, inspect before
use. You can ignore it, test it, or adapt selected parts in your workspace.
Nothing here changes the current scoring rules, permissions or budget.

For a standalone observation (including a negative result), you can skip making
a directory. Cite 1-16 completed practice IDs from this run, for example:

    hb researcher share --note '...' --scope '...' --recheck '...' --from s0001 r0003

This saves only a GUIDE.md with your note (up to 1800 characters), observed
scope and conditions for retesting (up to 500 each). References to runs,
scores and environment commands stay here for review, even if you cite an
invalid run. `--from` alone adds references to a normal directory share.

Record a judgment about an input material if useful, using its folder name:

    hb researcher review 0001-experience --decision adapt --why '...' --from r0002

Choose use, adapt, set-aside or unsure. References are optional. A later review
does not erase the previous one. See `hb researcher list` for the most recent
20 assessments. These are developer judgments, not instructions or scores.
