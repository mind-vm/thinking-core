# ADR-0041: A script may hold raw text between two marks

- **Status:** Exploring
- **Confidence:** Low — one model, 150 short writing tasks and two whole runs
- **Decided:** 2026-12-24
- **Last reviewed:** 2026-12-24
- **Consumers:** every host of `sandbox` whose scripts write files; codeit first

## Context

The model acts by writing JavaScript ([ADR-0004](0004-code-as-action.md)), and a
coding agent's JavaScript is mostly other source code in a string. That code has
backticks, quotes and `\n` of its own. A backtick ends the template literal, and
`\n` becomes a line break without any error
([bench step 9](../bench/09-writing-code-from-javascript.md)). Repairing such a
script afterwards is a guess, and checking the file needs a parser per language.

## Decision

**A script may write `<<<END`, then text, then a line that is only `END`. The
sandbox makes a string literal of it before the script is parsed.**

- **Nothing in the text is special**, whatever language it is in. Any word can
  take the place of `END`, for a text that has that line itself.
- **The end is a whole line, not indented.** `END;` is text, because SQL has it.
  In 30 recorded blocks the model never wrote it any other way.
- **`<<<` means nothing in JavaScript**, so no script that ran before changes. A
  script that parses is left alone, so the mark may stand in strings and comments.
- **Line numbers hold.** The literal is followed by as many line breaks as the
  block had, so an error points into the script the model wrote.
- **It lives in `sandbox`**, because `WorkspacePack` declares it and must be right
  in every host. `sandbox.ExpandRawText` is exported for a host that parses
  scripts itself; the loop gives `Config.ScriptCheck` the expanded script. The log
  keeps what the model wrote.

## Consequences

**Buys.** On 30 writing calls each: 11 failures with template literals, 2 with
this, and the least output of the four forms tried. That is for new files; see Open.

**Costs.**
- Scripts are no longer pure JavaScript. An editor marks them, and
  `workflow/scriptcheck` and `workflow/diagram` report the block as a syntax error.
- A model may escape out of habit, and the backslashes then arrive in the file: 2
  of 60 calls.

## What would change our mind

- Another model does not use it, or ends the text wrongly more often than it used
  to break template literals.
- The text beside the script (`texts`) works with a later model. That would keep
  the script pure; GLM filled the field with noise.

## Cost of change

Low to add to, medium to take back: stored scripts that hold a block need the
expansion to run again.

## Open

- Edits. In two whole runs the model kept to template literals when it changed a
  file: raw text in 1 of 17 scripts, after an error whose hint named it. The
  declaration shows only `writeFile`. The text also ends with a line break, which
  fits whole lines and not a piece of one.
- Other models than GLM-5.3 Flash.

## Revisions

- 2026-12-24 — Written and built.
