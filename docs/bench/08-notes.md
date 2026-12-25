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

## A note and nothing else

2026-12-25. Told to start each script with a note, GLM-5.3 Flash sometimes writes only the
note. In 15 JavaScript runs that was 30 of 972 scripts, and work or the answer always came
next. In the second run in Python it came 14 times in a row, "Done. Answer now.", after the
work was finished: 0.57M of the run's 1.10M tokens. All it had read in between was that the
script printed nothing.

codeit now answers such a script: *Your note is kept, but that script did nothing else. If
the task is done, call answer(result) in the next script. If not, put the note and the work
it announces into one script.* Tried on recorded points (18 calls, 488k tokens):

| next reply | as it was | with the message |
|---|---|---|
| in the loop, 5 replies | 3 notes only, 2 answers as plain text | **5 `answer()`** |
| in the middle of work, 4 points | 4 work | 3 work, 1 note only |

The loop is one run, so this shows that the message ends it, not how often it occurs.

In whole runs the message did less: in 2 of 3 Python runs three or four such scripts still
followed each other at the end.

## Python goes without

2026-12-25, GLM-5.3 Flash, recorded points of Python runs, 0.70M tokens. A script that is
one call to `note()` looks complete; a comment alone does not.

| prompt | scripts that did nothing | intent written down |
|---|---:|---:|
| `note()`, as in JavaScript | 8 of 18 | 9 of 10 |
| asks for a comment instead | 2 of 18 | 3 of 15 |
| asks with an example, no notes in the history | 0 of 21 | 2 of 9 |
| does not ask | 0 of 3 | 0 of 3 |

The third column counts scripts that did something; in the third row only those after the
first call. The model comments where it sees comments and not because it is told to, so
Python has neither `note()` nor a request for comments. Whether runs get worse without
notes is not known: the four of four above are JavaScript.

## Tried and left out

- **A plan in the check-in.** One that named the task's parts got 10 edits at 15 points
  against 5 for the question alone; a neutral one ("find the cause, change it, test it")
  got 6 against 9. The first had given the answer away.
- **`plan()` with a reason**, for long tasks only: 0 of 30 in the first eight scripts.
- **Text beside the script** (`texts[0]`, so nothing needs escaping), declaration alone:
  used once in 16.
