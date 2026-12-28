# File-Answer Solver Prompt

Read `instruction.md` and `input.json` in the current workspace, solve every item
listed under `"items"`, and write a single UTF-8 JSON object to `answer.json`:

```json
{
  "answers": {
    "q1": 0,
    "q2": 0,
    "q3": 0,
    "q4": ""
  }
}
```

 Rules:
- Preserve exact numeric precision for numbers (no unit suffixes inside numeric fields).
- Trim surrounding whitespace for string answers.
- Ensure every requested item key is populated before finishing.
