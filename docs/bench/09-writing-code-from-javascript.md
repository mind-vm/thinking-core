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

- **`writeFile` takes the lines of the file** (added 2026-12-24). The declaration is
  `writeFile(path, lines: string[])`. Each line gets the quotes that fit it, and a line
  break inside an entry is refused, which turns the silent mistake into an error. A plain
  string is still written as it is, undeclared: scripts that read a file, change the text
  and write it back need it.

## Lines, raw text or as before

GLM-5.3 Flash, one call per try, 30 tries per cell, on files and edits chosen for their
awkward lines. A failure is a script that was refused or a file that came out damaged.

| | new files | edits | both |
|---|---:|---:|---:|
| one template literal, as before | 11 | 4 | 15 |
| raw text blocks (`<<<END` … `END`, expanded before parsing) | 2 | 5 | 7 |
| **lines in `writeFile`, `editFile` unchanged** | 3 | 3 | **6** |
| lines in both, long template literals refused | – | 8 | – |

- The gain is in new files. For edits, 3, 4 and 5 are the same number.
- `editFile` keeps its strings. With lists there, the model read
  `editFile(path, [a, b], [c, d])` as two edits. A wrong `\n` in the text to find already
  fails loudly, because nothing matches.
- Raw text was as good for new files, but it is syntax that is not JavaScript, and
  everything that parses a script would have to know it. In two whole runs it was used
  in 1 of 17 scripts that wrote or edited.
- Two whole runs with the built version. A small task with three new files full of
  backticks and `\n`: lines every time, no damaged file. A bug fix in this repository:
  solved, with `editFile` only, so it says nothing about lines.
- Limits: one model; the last two rows were added after the first results; one edit task
  was unfair and was judged again for all.

## What we did not do

- **Repair the script** by escaping the inner backticks. Of 81 broken scripts 40 had no
  repair that parses, 21 more than one, 20 exactly one. Of those 20, ten then wrote a
  broken Go file, mostly for the second reason. An error is better than that.
- **Send the text beside the script** (`texts[0]`). It would end both problems. Offered by
  its declaration alone, it was used once in 16.
- **Check the file with its language's parser.** It would find all of them, one language at a
  time.
