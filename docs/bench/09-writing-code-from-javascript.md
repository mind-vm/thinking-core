# Writing source code from JavaScript

2026-12-22, GLM-5.3 Flash, 62 recorded coding runs. A script writes a file by putting
its text into a template literal. Two things go wrong.

**A backtick in the text ends the literal.** The script does not parse and nothing
runs. 46 of 643 scripts that write with a template literal; the next try works in 68 of
74 cases. About 750 output tokens each time. A nuisance.

**`\n` becomes a line break.** `fmt.Println("x\n")` arrives in the file as an open quote and
a new line. No error says so; the model finds out from its next build. Broken Go strings
show up in 19 of 62 runs, and one long task ended with one.

## What we did

- **A notice for the second.** A template literal with real line breaks *and* `\n` almost
  always means the two characters. That is a fact about JavaScript, so it holds for any
  language in the file. Checked with `gofmt` on 245 scripts that wrote Go: 20 flagged, all
  20 broken, 16 broken ones missed.
- **A check before the run for the first, when the script still parses** (added
  2026-12-24). ``MustCompile(`-+`)`` inside a template literal is one text minus another;
  a small local model wrote `NaN` into a file that way and blamed the environment. The
  check refuses arithmetic with a template literal, and one used as a tag or a function.
  Of 4870 recorded scripts, 1130 with a backtick, it flags 11, all of them
  this mistake: 9 of the first kind and 2 of the second. It looks at the script only, so
  it holds for any language. It misses a cut that leaves ordinary JavaScript, like `+`.
- **The hint for the first fits the channel.** It used to advise a fenced block after the
  script on the tool channel too, where a reply has no place for one (1 of 5593 calls).
- **"State is unchanged" lists what did happen.** After a throw a model took it to mean
  that its files had not been written either.

Whether runs get shorter by it is not measured.

## What we did not do

- **Repair the script** by escaping the inner backticks. Of 81 broken scripts 40 had no
  repair that parses, 21 more than one, 20 exactly one. Of those 20, ten then wrote a
  broken Go file, mostly for the second reason. An error is better than that.
- **Send the text beside the script** (`texts[0]`). Offered by its declaration alone, it was
  used once in 16; with the reason beside it, see below.
- **Check the file with its language's parser.** It would find all of them, one language at a
  time.

## Four ways to write a file, side by side

2026-12-24, GLM-5.3 Flash. Ten small files (Go, shell, Python, JavaScript, Markdown), each
with two or three awkward lines it had to contain word for word, three times each. One
call per file, no history, codeit's prompt plus a paragraph with the reason. 0.38M tokens.

| 30 calls each | used | refused | file damaged | failures | output tokens |
|---|---:|---:|---:|---:|---:|
| template literals, as today | – | 6 | 5 | 11 | 572 |
| list of lines | 23 | 3 | 2 | 5 | 865 |
| text beside the script | 19 | 7 | 3 | 10 | 967 |
| raw text, `<<<END` | 29 | 0 | 2 | **2** | 508 |

The rule was fixed before: used in half of the calls, at least four failures fewer than
today, fewest wins. After the first round the judge was corrected in two places (a missing
`require`, and lines the model had deliberately put differently) and all replies were judged
again. Calls that wrote nothing (4, 4, 6, 1) are not failures.

Raw text is built in ([ADR-0041](../adr/0041-a-script-may-hold-raw-text.md)). The same 30
calls with the built prompt and the real expansion: used 29, refused 0, damaged 2.

Read by hand, two of these four damaged files are sound and only put the line into a longer
one; the judge is strict there, for every column. The other two are escapes written out of
habit, which raw text keeps.

**In two whole runs it was hardly used.** Both bug fixes were solved (hidden tests and own
suite pass; 19 calls and 0.32M tokens, 46 calls and 1.58M). Both change files that exist, and
there the model stayed with template literals: raw text in 1 of 17 scripts that write or edit.
That one followed a syntax error over an inner backtick, whose hint names raw text, and it
worked at once. So it helps with new files and as the way out of an error. For edits nothing
is shown yet.

Not covered: other models.
