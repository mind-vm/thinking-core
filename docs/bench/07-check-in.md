# Asking a run where it stands

2026-12-22, GLM-5.3 Flash. Some runs of [05](05-real-bugs.md) and
[06](06-reading-many-files.md) read until the cap: 120 scripts, no edit, at the end
windows of three lines, each one line further than the last. It happened with
three of the five prompts we tried.

## What goes on

- **The model stops thinking.** In 2571 recorded calls it reasoned after 48 of 52
  user turns and after 531 of 2519 script results (21 %).
- **It already knows.** Asked at script 75 of four such runs, three described the bug
  and the fix. Asked how it works: "I have no counter", "I keep going on momentum".
  The sentence it said would have helped was in its prompt.

So a better prompt is not the way in. Something outside has to count, and speak.

## One decision

15 points at scripts 35 to 75 of five runs that read for a long time, one reply each:

| at the end of the conversation | thinks | edits or runs something |
|---|---:|---:|
| nothing | 1 | 0 |
| a note in the script's result | 7 | 3 |
| user turn: "Continue." | 11 | 0 |
| user turn: make the change, or name the missing fact | 14 | 4 |
| user turn: what do you know, what is missing, is it enough? | **15** | **5** |

It has to be a user turn, and it has to ask. That is `Config.CheckIn`; codeit asks
after every 15 scripts in a row that neither changed a file nor ran a command.

## Whole runs

Same prompt, same limits (120 calls, 8 minutes), with and without:

| | without | with |
|---|---:|---:|
| ended by itself | 3 of 6 | 8 of 8 |
| solved | 5 of 6 | 8 of 8 |
| calls, grant | 120 · 120 | 48 · 52 · 65 · 59 |
| calls, ownfiles | 77 · 47 | 24 · 37 |
| calls, finalize | 86 · 42 | 25 · 61 |

After the question a run acted within 0 to 11 scripts. Those 14 runs used a draft of a
new prompt. With the prompt on main:

| | without (9 runs, from 06) | with (6 runs) |
|---|---:|---:|
| ended by itself | 9 | 6 |
| solved | 9 | 5 |
| calls, mean | 59 | 43 |

The unsolved one closed the hole in `grant` and asks once too often: a call with
only another timeout is a new question.

So the check-in makes runs shorter and ends the endless ones. That it solves more is
not shown. Few runs, one model, three tasks.

## Not looked at

Other agents look for the same call repeated (Crush, Cline) or have a model judge the
conversation (Gemini CLI). The first would have missed these runs: no two reads were
the same.
