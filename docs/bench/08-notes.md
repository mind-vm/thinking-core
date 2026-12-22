# Keeping notes

2026-12-22, GLM-5.3 Flash. A model's reasoning is not sent back to it: of its earlier
turns it sees the scripts and the results. The idea: let it write down what it intends,
so that it can compare later.

## A function is not used because it is there

`note(text)` does nothing; the text stays in the script, and the script in the
conversation. 18 points (start of a run, after three scripts, before the first edit),
one reply each:

| in the prompt | uses it |
|---|---:|
| `plan`, `note` or `think`, the declaration alone | 0 · 0 · 0 |
| and a line that says when to call it | 2 · 4 · 2 |
| **`note`, with a role and a reason** | **11** |

The text that worked: "You are an experienced JavaScript developer who keeps notes. Start
each script with note(...) … Later you compare what happened with what you intended, and
you notice when you are no longer getting closer." In whole runs it lasts: 317 of 410
scripts had a note.

## Two longer tasks

Taken from this repository's history, with the tests of the real change hidden:
**harden** (0421ee2: close `eval` and every way around it, add `Config.ScriptCheck`) and
**state** (#34: `state` cannot be replaced or shadowed, unsavable values are reported,
existing tests move along). 15 minutes, 250 calls, two runs each. Both arms have the
check-in of [07](07-check-in.md).

| | without | with notes |
|---|---:|---:|
| passes every hidden test | 1 of 4 | **4 of 4** |
| calls, harden | 86 · 120 | 69 · 61 |
| calls, state | 93 (time) · 250 (cap, does not build) | 250 (cap) · 134 |

Two hidden checks were loosened after the runs, and all runs graded again: one insisted
on a lower-case "write the", one on an empty `state` where the task only asks that no
data be visible. The first cost a run without notes its pass, the second two with.

Only where a script stays in the prompt: on the text channel the loop leaves out the
bodies of earlier scripts, so codeit does not offer notes there.

Eight runs, one model. Enough to keep it, not to put a number on it.

## Tried and left out

- **A plan in the check-in.** One that named the task's parts got 10 edits at 15 points
  against 5 for the question alone; a neutral one ("find the cause, change it, test it")
  got 6 against 9. The first had given the answer away.
- **`plan()` with a reason**, for long tasks only: 0 of 30 in the first eight scripts.
- **Text beside the script** (`texts[0]`, so nothing needs escaping), declaration alone:
  used once in 16.
