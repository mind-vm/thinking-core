# codeit on three real bugs

2026-12-22. The polyglot tasks are one small file each. This asks whether the
agent finds its way in a repository of about 1,000 files: thinking-core itself.

## Setup

Three bugs this repository had, each given as a report of the symptom. The
agent got the tree before the fix, without the git history and without the
modules `workflow` and `codeit`. A run is **solved** when the tests of the
real fix pass (for the exec bug, a test of the same behaviour that does not
fix the wording) and the repository's own suite still does.

| task | what is wrong |
|---|---|
| finalize | a cancelled run leaves no summary in the session store (#200) |
| grant | an exec approval ignores environment, directory and input (#202) |
| ownfiles | a file the run wrote itself counts as unread (#197) |

`codeit run --mode auto`, 120 calls and 8 minutes at most, two repetitions.
**Baseline** is the prompt as it was. **Guided** adds five lines: platform,
date and top-level listing; read many places in one script; change once the
cause is known; answer when the tests pass.

## Result

| | solved | said done, was not | time out | out of calls | calls | uncached prompt | output |
|---|---:|---:|---:|---:|---:|---:|---:|
| GLM-5.3 Flash, baseline | 4/6 | 0 | 0 | 2 | 93 | 89k | 43k |
| GLM-5.3 Flash, guided | 5/6 | 1 | 0 | 0 | 56 | 62k | 58k |
| DeepSeek V4.1 Flash, baseline | 2/6 | 0 | 4 | 0 | 58 | 80k | 100k |
| DeepSeek V4.1 Flash, guided | 3/6 | 0 | 4 | 0 | 62 | 81k | 109k |

Means per run. One DeepSeek run counts as solved although it was cut off by the
clock: its fix was in place.

- **Guidance saves GLM four calls in ten.** It read one file per script before.
  Both runs that had ended at the cap were finished with it. It writes more per
  call, and the wall time stayed the same (about 4 minutes).
- **DeepSeek gains nothing clear.** It thinks for a long time, about 100k output
  tokens a run, and ran into the clock in 8 of 12.
- **Solved: 8 of 12 against 6 of 12 proves nothing** at this size. The calls and
  the runs lost at the cap are the reason to keep the text.
- **The one false success** was a reply that announced the fix and ended the
  run. `Config.ProseCheck` now sends such a reply back (#210).
- **50 calls are too few.** In a first pass with that cap, GLM was cut off with a
  working fix in place, and DeepSeek had read for 50 calls and changed nothing.

## What it does not show

Three tasks of one Go repository with good tests and precise reports, two
models, two repetitions. Not vague requests, not other languages, not design.
