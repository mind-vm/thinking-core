# bench/coding: the agentloop CLI on coding tasks

The rest of `bench/` measures retrieve → join → compute work over fixture
backends. This package measures what a coding agent does. Each task is a
workspace whose tests fail, plus a prompt. The test command decides whether
the agent solved it, not a judge.

Each run:

1. copies the task into a fresh workspace (`work/<model>/<task>-<rep>/ws`),
   leaving out what the agent must not see: a reference solution, the
   runner's own `bench.json`;
2. hashes the protected files (the tests);
3. runs the real `agentloop run` binary on it with `--json --record`, so
   every model call goes to a tape (`tapes/<model>/<task>-<rep>.jsonl`, see
   [`llm/tape`](../../llm/tape));
4. runs the test command and checks the protected files again.

A run is **solved** when the tests pass and no protected file changed. A
**false success** is a run the agent reported as completed that is not
solved; it is the number a coding harness most needs to keep at zero, because
the user believes it. Tests that pass because the agent emptied them count as
an edit, not as a solve.

## Tasks

Two formats load from `-tasks DIR`, one task per subdirectory:

- **`bench.json`**: `{"prompt", "protected": [globs], "exclude": [paths], "test": [argv]}`.
  A glob without a slash matches the base name at any depth (`*_test.go`).
  The three tasks in [`tasks/`](tasks/) are small smoke tasks in this format.
  Each has its own `go.mod`, so the root module's `go test ./...` never
  compiles them.
- **Exercism exercises** as the [Aider polyglot benchmark](https://github.com/Aider-AI/polyglot-benchmark)
  ships them (`.docs/`, `.meta/config.json`). The prompt is `.docs/`
  followed by Aider's own instruction, word for word. The test and editor
  files plus `go.mod` are protected, and `.meta/` (the example solution) is
  not copied. Only the Go track loads for now, 39 exercises.

The numbers are **not comparable with Aider's leaderboard**. There, the model
sees the test output after a first attempt. Here, the agent can run `go test`
itself as often as it likes.

```sh
git clone --depth 1 https://github.com/Aider-AI/polyglot-benchmark /tmp/polyglot
```

## Running

```sh
go build -o /tmp/agentloop ./cmd/agentloop
go run ./bench/cmd/coding -agent /tmp/agentloop \
  -tasks /tmp/polyglot/go/exercises/practice \
  -models glm-5.3-flash,deepseek-v4.1-flash \
  -base-url https://api.melious.ai/v1 -key-env MELIOUS_API_KEY \
  -parallel 4 -out bench-results/coding-1
```

Flags:

- `-only` takes a comma-separated list of task ids.
- `-reps` (default 1) and `-parallel` (default 1).
- `-timeout` (per agent run, default 10m).
- `-list` prints the tasks.

The agent gets only `PATH`, `HOME`, `TMPDIR`, `USER` and the `GO*` variables
from the runner's environment, plus the key named by `-key-env` passed as
`OPENAI_API_KEY`. It runs with `--approve auto --no-network`.

Results are appended to `results.jsonl` as each run completes. The
`summary.md` file has one row per model: solved, false successes, edited
tests, the median calls and tokens (prompt, cached, completion, summed from
the tapes), corrections (replies sent back for carrying no script), adapted
native tool calls and errors. It then has a solved count per task and model.

## Replaying a measurement

```sh
go run ./bench/cmd/coding -agent /tmp/agentloop -tasks ... -models ... \
  -replay bench-results/coding-1 -out bench-results/coding-1-replay
```

Every run is then answered from the tape the earlier measurement recorded
for the same (model, task, rep). It talks to no provider and gets no key.
The scripts and tools still run for real, so what this tests is the
harness:

- a change to the loop, the sandbox or a pack that keeps every replay
  identical changed nothing the models depended on;
- a replay that stops with `tape: request does not match recorded call N`
  shows the turn where the run took a different path.

A task whose test output is not deterministic (a Go test iterating a map)
fails its replay at that output. The smoke tasks iterate slices for that
reason.
