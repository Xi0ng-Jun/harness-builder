# Use a bank exam with your own practice tasks

`alw/reserve` selects all **14** IDs in the packaged [ALW manifest's `sets.reserve`](../src/harness_builder/tasksets/alw.toml). This is one selectable exam group, not the existing `alw` exam split. The repository supplies IDs and family labels, **not** the task contents. ADB is not a released bank exam group.

## Configure the site and project

In the existing `site.toml`, add a **top-level** key (before the first table):

```toml
task_bank = "/srv/hb-private/task-bank"
```

An operator provisions licensed local Harbor task directories under `<task_bank>/alw/<task-id>/`. There is no downloader. Keep the bank private to the researcher account and writable for the usage record. Public materials must not overlap the bank.

In `project.toml`, replace **only the `[tasks]` table**, keeping the rest of your experiment configuration:

```toml
[tasks]
path = "./my-practice"            # my-practice/filter-01/task.toml, instruction.md, …
practice = ["filter-01"]
exam_group = "alw/reserve"        # use instead of exam or taskset
groups = { filter-01 = "my-filter-family" }
```

`groups` is optional. Assign the same family label to related tasks, including known bank relatives. Known ALW IDs retain their manifest families. A repeated ID, a family spanning the two sides, or a byte-identical `instruction.md` across the split is rejected. Hash comparison does **not** detect paraphrases. Each custom practice task must declare its own Harbor `artifacts` and provide its oracle (`solution/solve.sh`) for `tasks check`. Bank exam tasks can use the manifest's artifact fallback; `tasks check --run` checks one of them at a time with a saved product (`--reference DIR --score N`), not an oracle. Mixed projects publish scores only, not extra verifier files. Ordinary local `exam = [...]` and named-taskset projects keep their existing selection behavior.

From the project directory (omit `--site` for a project-local `site.toml`):

```sh
hb-host --site /srv/hb/site.toml tasks list
hb-host --site /srv/hb/site.toml tasks check
hb-host --site /srv/hb/site.toml setup
```

`tasks list` needs only the site configuration and bank directory. It prints one line per group, for example `alw/reserve  14 tasks, used by 0 project(s)`. This is a catalog, **not an inventory check**: listing never opens the task directories. `tasks check` reads the selected source directories; setup copies them into a private scenario and shows the developer only the practice tasks (without `tests/` and `solution/`).

## What counts as a use?

`uses` counts **distinct projects that ran setup with this group**. Setup appends one line (group ID, project name, absolute path of `project.toml`, UTC time) to `usage.jsonl` in the bank folder, unless that group and project path are already there. Running setup again for the same project is still one use; a different project path counts separately, even for the same name. `tasks check` and listing do not count. This is not an exam-attempt counter.
