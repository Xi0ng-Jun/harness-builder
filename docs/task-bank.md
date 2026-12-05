# Use a bank exam with your own practice tasks

`alw/reserve` selects all **14** IDs in the packaged [ALW manifest's `sets.reserve`](../src/harness_builder/tasksets/alw.toml). This is one selectable exam group, not the existing `alw` exam split. The repository supplies IDs and family labels, **not** the task contents. ADB is not a released bank exam group.

## Configure the site and project

In the existing `site.toml`, add a **top-level** key (before the first table):

```toml
task_bank = "/srv/hb-private/task-bank"
```

An operator provisions licensed local Harbor task directories under `<task_bank>/alw/<task-id>/`. There is no downloader. Keep the bank private to the researcher account, writable for usage records, on a local Linux filesystem supporting `flock`. Do not edit task contents during setup. The practice source, public materials, runtime sources/store, configuration files, scenario and state must not overlap the bank; don't place links into it.

In `project.toml`, replace **only the `[tasks]` table**, keeping the rest of your experiment configuration:

```toml
[tasks]
path = "./my-practice"            # my-practice/filter-01/task.toml, instruction.md, …
practice = ["filter-01"]
exam_group = "alw/reserve"        # use instead of exam or taskset
groups = { filter-01 = "my-filter-family" }
```

`groups` is optional. Assign the same family label to related tasks, including known bank relatives. Known ALW IDs retain their manifest families. A repeated ID, a family spanning the two sides, or a byte-identical `instruction.md` across the split is rejected. Hash comparison does **not** detect paraphrases. Each custom practice task must declare its own Harbor `artifacts` and provide its oracle for `tasks check`. Bank exam tasks can use the manifest's artifact fallback; qualification uses a saved submission, not an oracle. Mixed projects publish scores only, not extra verifier files. Ordinary local `exam = [...]` and named-taskset projects keep their existing selection behavior.

From the project directory (omit `--site` for a project-local `site.toml`):

```sh
hb-host --site /srv/hb/site.toml tasks list
hb-host --site /srv/hb/site.toml tasks check
hb-host --site /srv/hb/site.toml setup
```

`tasks list` needs only the site configuration and bank directory. It prints, for example, `{"groups":[{"id":"alw/reserve","tasks":14,"uses":0}]}`. This is a catalog, **not an inventory check**: listing never opens the task directories. Preflight checks the selected source directories; setup copies them into a private scenario and exposes only the practice instructions to the developer.

## What counts as a use?

`uses` counts **distinct projects that published a scenario with this group**. The private `.hb-usage.json` file in the bank records the group ID, project name, absolute project configuration path (its identity) and UTC timestamp of first publication. Preflight, listing, duplicate setup attempts and failed publications do not count. Rebuilding at the same path is still one use; a different project path counts separately, even for the same name. This is not an exam-attempt counter.

Setup serializes publication with a lock on the bank directory and atomically replaces the ledger. A pending record is counted only when its unique receipt was renamed into the final scenario. If a process dies during publication, leave the bank and scenario in place: listing resolves the receipt without writing, and the next new publication checkpoints recovered records. Back up the private ledger; don't delete receipts or manually edit it. The lock coordinates cooperating local setup processes, not arbitrary filesystem writers or privileged users.
