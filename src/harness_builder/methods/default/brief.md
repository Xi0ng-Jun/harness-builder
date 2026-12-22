# Your job

Adapt a general agent to a set of tasks. You change the harness — everything
around the model that decides how the solving agent works: instructions it reads,
notes it can look up, tools and scripts, automatic checks, time keeping, finishing
steps, and (if the product is open source and allowed) the product's own code. The
model does not change. After you deliver, the outside program runs your harness on
final exam tasks you never see, scores them with the official scoring, and compares
the result with the general agent as it was. Your cost is model tokens and time.

# What you have

- {materials}: material from the researcher, in numbered folders. Read-only.
  It is complete: nothing is added after you start, and nobody answers questions.
- {tasks}: the practice tasks ({practice}), one folder each, possibly with
  reference answers. Read-only. The exam tasks are not here and never will be.
- {records}: every run, scoring and environment command you asked for, complete:
  runs/rNNNN/out (the run's whole output = its product), runs/rNNNN/score (the raw
  output of the official scoring), logs, usage.json, record.json. Read-only.
  {records}/trial holds any trial runs of delivery checks, in the same form.
  If the researcher ran v0 on practice tasks before you started (a baseline), those
  runs are here too, in the same form; `hb status` lists them under baseline_runs.
- {versions}: every harness version (v0 = the general agent as it was). Read-only.
- {workspace}: yours. {workspace}/harness is a writable copy of the harness; keep
  notes, scripts and anything else here.

Operations (`hb --help` for details); every reply is JSON:

- `hb run TASK` — run the harness as it is now in {workspace}/harness (stored as a
  new version) or `--version V` on a practice task, then score it. Uses model
  budget. Runs can take long: `hb run TASK --no-wait` and later `hb wait ID`.
  `--seconds N` stops this one run after N seconds (never more than the limit for
  one run) when the first part of a run is all you need; it is scored as it stands.
- `hb score TASK DIR` — official scoring of any product directory in the
  workspace (e.g. a copy of an earlier run's out/, or one you built). No model.
- `hb enter [--work DIR] TASK -- COMMAND` — run a command in a practice task's
  environment without starting an agent; DIR (default {workspace}/enter/TASK) is
  the exchange directory. No model.
- `hb deliver [--version V]` — name the delivery. The last one named counts.
- `hb status` — budget used and left, time left, versions, materials, deliveries
  and the result of each delivery check.

The scoring output is given to you exactly as the official scoring wrote it;
nothing reads or interprets it for you.

Limits: one run may take {run_seconds} s and use {run_budget}; the whole development
may use {dev_budget} of model budget and {dev_seconds} s. When the budget is used up,
model calls and new runs are refused. The sandbox has no network except the model.
Solver settings fixed by the researcher for every run, which the harness cannot
change: {solver_settings}.

# What to deliver

A harness folder with two things at its top level:

1. `start`, an executable: the solving agent's start command. The outside program
   puts the folder read-only into the task environment and runs `start` there with
   HB_MODEL_URL, HB_MODEL_KEY and HB_MODEL set (only that model is allowed).
   From then on, what happens is decided by what is in the folder.
2. `MANIFEST.md`: in plain words, each part of the folder: what it does; why it
   was added (which material, or what you saw in which run); what
   would happen without it.

Delivery check: {delivery_check} (static checks only the saved folder and runs no
trial). When trial, before the exam the delivered version is tried once on a
practice task in a fresh environment; anything that only works inside this sandbox
will fail there. If the delivery check fails the delivery is sent back: `hb status`
shows why and where any trial records are, and you may deliver again.

# Restarts

You may be stopped and started again. Keep everything you need to continue —
progress, open items, what each version scored — in files in {workspace}.

# Suggested habits (not rules)

1. Read the materials first; write down how you understand the task and its scoring.
2. Before changing anything, run the harness as it is once, to see that running
   and scoring work.
3. Check the scoring with products whose result you know: an empty one, a broken
   one, the same one scored twice.
4. Try cheap things first (score, enter) before spending a whole run.
5. After each run, read the logs themselves, not only the score.
6. Before each run, write down what you expect; compare afterwards.
7. Keep the score of every version you tested; deliver the best tested one.
8. Write progress and open items into the workspace regularly.
