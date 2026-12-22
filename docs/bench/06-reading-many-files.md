# Reading many files at once

2026-12-22, GLM-5.3 Flash. Half of the scripts in the runs of
[05](05-real-bugs.md) read files, 1.2 places each. The idea: a function that
takes a list, `readFiles(["a.go", "b.go:10-60"])`, makes a model bundle, because
the shortest thing its signature allows is what it writes.

## One decision instead of a whole run

A full run takes minutes, and its call count varies from 20 to 120 for the same
task. So most of this was measured on one decision: take recorded
conversations at a point where the model went on to read, change the API or the
hint in the system prompt, ask for one reply, and count what its script reads.
Three probes of 24, 45 and 36 such points, each under two minutes.

| in the prompt | places per reading script | scripts with more than one |
|---|---:|---:|
| `readFile`, no hint | 1.24 · 1.32 · 1.25 | 24 · 28 · 25 % |
| `readFile`, hint to loop | 1.43 · 1.38 · 1.47 | 35 · 35 · 34 % |
| `readFiles` too, no hint | 1.50 · 1.26 | 32 · 23 % |
| `readFiles` too, hint that uses it | **1.70 · 1.61 · 1.62** | **57 · 41 · 50 %** |

- **The signature alone does nothing reliable.** The model takes to the function
  at once and passes one file. A good first probe (1.50) did not hold.
- **Signature and hint together do**, a little, in all three probes.
- **Full runs, 9 per arm:** 59 calls against 72, solved 9 against 7. In line with
  it, and too few to prove it. (Two solutions count that my check first refused
  over wording.)

## Dropped

- **`writeFiles({path: content})`:** offered in nine runs, used in none. The model
  edits.
- **`editFiles({path: [[find, replace], …]})`:** 13 points, no more edits per script.
- **Larger example ranges** (`limit: 400` for `80`, "read generously"): the number
  of lines read did not change.

## Open

57% of reading scripts open a file the run had read before, 23% the one of the
script just before; three in ten reads ask for lines already shown. That is
where the calls go, and nothing here changes it.
