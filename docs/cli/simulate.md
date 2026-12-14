---
description: Run scenarios offline against a definition with nothing real behind them, and run model probes on the real model with a hard cost cap.
sidebar:
  order: 8
---

# `workflow simulate`

`workflow simulate` runs scenario files against a definition with no database,
no network and no model behind them. The report is JSON on stdout (an array for
a directory) and one line per run goes to stderr.

```sh
workflow simulate --scenario scenarios/ --definitions .
```

| flag | meaning |
| --- | --- |
| `--scenario FILE\|DIR` | the scenario, or a directory of `.yaml`, `.yml` and `.json` scenarios (required) |
| `--definition FILE` | a definition JSON, used when a scenario names it |
| `--definitions DIR` | a directory of definition JSON files, found by id |
| `--policy FILE` | the tenant policy JSON, default `{}` |
| `--runs N` | times each scenario runs; a model probe takes its runs from the file |
| `--out FILE` | write the report here instead of stdout |
| `--coverage FILE` | what the runs covered of the workflow's diagram, as Flowit status JSON |
| `--probe` | run the model probes on the real model (spends money) |
| `--max-cost-micros N` | with `--probe`, the most the whole command may spend; required |
| `--parallel N` | with `--probe`, runs of one probe that ask the model at once, 1 to 8, default 4 |

Exit codes: `0` every run passed (a probe: its threshold was met), `1` an
expectation failed (a probe: its threshold was missed), `2` usage or a file that
does not parse, `3` the simulator could not carry a run out (a probe: a run ended
in error and the threshold was not met).

## Model probes

A model answers differently each time, so one run proves little. A **probe** is a
scenario that runs N times on the real model and counts how many runs pass:

```yaml
name: klassifizieren_probe
agent: klassifizieren
input: "Meier GmbH bestellt Wartung für 4200 EUR, Rechnung an buchhaltung@meier.example"
model: real
probe: { runs: 20, pass: 18 }
expect:
  status: completed
  answer:
    json: { kunde: "Meier GmbH", betrag: 4200, email: "buchhaltung@meier.example" }
```

- `runs` is 1 to 50. `pass` defaults to `runs` and may be 0 to `runs`. The
  threshold is in the file on purpose: CI decides by what was reviewed, and a
  `--runs` that differs from `probe.runs` is refused.
- `max_cost_micros` may cap the one probe further than `--max-cost-micros` does.
- A probe is `model: real` with a probe block, and not with `llm:`, `shadow:`,
  `replay:` or `case:`. The world is made up: the scenario answers functions as in
  any simulation, and a function it does not answer is a gap, never a real
  read.
- A workflow probe asks the real model for each child the scenario does not
  answer itself (no `returns`, `error`, `llm` or `sequence`) and whose definition
  is given. A probe in which every child is stubbed asks no model and is refused.

```sh
export OPENAI_API_KEY=... OPENAI_BASE_URL=...
workflow simulate --probe --max-cost-micros 300000 \
  --scenario probes --definition probes/definitions/klassifizieren.json
```

```text
klassifizieren_probe: 20 of 20 passed (needs 18): met, 0.0038 USD, model claude-haiku-5.5
```

Without `--probe` the files are listed on stderr
(`1 model probe(s) not run: model probe (pass --probe): probes/klassifizieren.yaml`)
and not run, and the exit code ignores them. A CI job that is meant to catch a
prompt change must pass `--probe`: the listing is the only sign that it did not.

### What it spends

- The definition (and, for a workflow, each child that runs for real) must have
  `pricing` (`input_micros_per_mtok`, `output_micros_per_mtok`). Cost is counted
  from it and from the token counts the provider reports, so give the provider's
  actual rate. A provider that reports no usage costs nothing to the meter.
- `--max-cost-micros` caps the whole command. The check comes before each call
  and the count after it, so runs in flight can overshoot by their calls; with
  `--parallel 1` that is one call. Once spent, later runs end in error without
  asking the model. A definition's own `limits.budget_micros` also caps what one
  run spends on it.
- The model, endpoint and key come from `OPENAI_API_KEY`, `OPENAI_BASE_URL` and
  `OPENAI_MAX_RETRIES`. The model asked is the definition's `model`, not
  `OPENAI_CHAT_MODEL`.

### Verdicts

| verdict | meaning | exit |
| --- | --- | --- |
| `met` | at least `pass` runs passed | 0 |
| `missed` | fewer passed and none ended in error: the model got it wrong | 1 |
| `incomplete` | fewer passed and at least one run ended in error (cost cap, provider failure after retries) | 3 |

An errored run is never counted as passed. The report's `summary.probe` carries
`runs`, `passed`, `required`, `verdict`, `errors`, `checks` (how often each
expectation failed, in check order: 17 of 20 that always misses one check is a
different finding from one that misses at random), `model`, `cost_micros` and the
token counts. A probe is a frequency measured on one day against a provider that
changes, not a proof.

### What a probe sends

A probe sends the model what production sends: the same system prompt, the same
function declarations. The one difference is a function the scenario leaves
unanswered, which the model sees as not available; answer every function the
agent uses. A test compares a probe's requests with
`workflow/testdata/engine_prompts.golden.json`.

Probes run only here. `POST /v1/simulations`, the MCP `start_simulation` tool and
the assistant's `simulate` all refuse a probe scenario; `Simulate` runs one only
with `SimulationInput.Probe` set, and never on `Options.LLM`.
