# codeit

A coding agent for the terminal, built on thinking-core: the model works by
writing JavaScript or [Python](#python), and every call its scripts make passes a gate. The plan is
in [PLAN.md](PLAN.md) (German). Built so far: the agent, a full-screen session
and a headless command.

```sh
cd codeit && go build -o /tmp/codeit ./cmd/codeit
export MELIOUS_API_KEY=...

codeit                                     # a session on the full screen
codeit --continue                          # this workspace's latest session

codeit run "fix the failing test"          # asks before changes and commands
codeit run --mode auto-edit "..."          # changes files, asks before commands
codeit run --mode plan "how would you ..." # changes nothing, runs no commands
codeit run --continue "now add a test"
codeit sessions
```

On the screen, `enter` sends, `esc` stops the run, `shift+tab` changes the mode,
`ctrl+o` shows scripts, thinking and output in full (a click opens one),
`ctrl+l` lists the links to open in the browser and `/help` has the rest. `ctrl+b` opens the
files: a tree that marks what the agent read (`·`) and changed (`✎`), with a
preview below. `/diff` shows all its changes in this session, `/undo` takes back
those of the last message, and `@name` in a
message completes a path. A message written during a run is sent when it ends. An approval ignores the keyboard
until it has been quiet for half a second, so that typing cannot approve
anything.

Before you decide, you see what the call would do: a file change as a diff, a
command with its directory, environment and input. Control characters are
spelled out, so a file cannot paint over the change you are approving.

A message that has used a million tokens stops to ask whether to go on, and
again at two, four, eight million. It shows what was used and which files
changed. `ask_tokens` in the settings moves the first question, `0` turns it off.
Nobody can be asked without a terminal; `--max-tokens` ends a message there.

When a message ends with files that changed after its last command, a line names
them: nothing has run on them as they are now. It cannot tell whether an earlier
command was a check.

With `codeit run` the answer goes to stdout, the work to stderr. Without a terminal nobody can
be asked, so what needs a yes is refused; `--mode auto` is for that. It still
stops at a fixed list (`rm -r`, `sudo`, shells, `git push`, ...), which
catches a model's bad idea and is no protection against hostile code: a
command that runs can do whatever you can.

## What the model is told

`codeit prompt` prints the whole system prompt of this workspace and model,
taken from the request a run would send. No provider is called and no session
is left. Read it as a whole now and then: it grows a line at a time in many
places.

`codeit prompt --review` has the model read it as a developer who has
to use the API today, and say where it stumbles. `--by glm-5.3` picks another
reader. A review names what is unclear; whether a rewrite helps is for a
measurement ([`bench/cmd/probe`](../bench/cmd/probe)).

## Python

`"language": "python"` in the settings, or `--language python`, has the model
write its scripts in Python instead of JavaScript. [gpy](https://github.com/mind-vm/gpy)
runs them inside codeit, with 256 MB and 30 seconds of its own time per script;
commands and questions do not count. Approvals, modes, diffs and undo are the same.

- Variables stay from one script to the next, functions and classes do not.
- A session keeps the language it began with. The id of one in Python ends in `-py`.
- There is no `note()`; it led to scripts that did nothing else
  ([08](../docs/bench/08-notes.md)).
- Without JavaScript there are no `require()` and no modules `http` and `markdown`;
  `http_request()` takes the place of the first.
- A model that writes its own tool markup into the text is not understood here.
  Give it the channel `tool`.

It is the first step of [ADR-0043](../docs/adr/0043-agents-write-python-goja-goes.md).
JavaScript stays the default until both were compared on whole tasks.

## In herdr

Inside a [herdr](https://herdr.dev) pane codeit reports whether it works, waits
for you or is idle, and which session it shows. There is nothing to set up;
`codeit` has to be in the `PATH` for herdr to reopen a session.

## Settings

`~/.codeit/settings.json`, all optional:

```json
{
  "model": "glm-5.3-flash",
  "mode": "ask",
  "allow_commands": ["go", "git"],
  "ask_tokens": 1000000,
  "providers": {"openrouter": {"base_url": "https://openrouter.ai/api/v1", "key_env": "OPENROUTER_API_KEY"}},
  "models": {"my-local-model": {"channel": "text", "context_window": 32768}}
}
```

`--model openrouter:z-ai/glm-5.3-flash` picks a provider for one run.
`allow_commands` matches the name alone, so in `ask` and `auto-edit` a listed
`git` covers `git push` too. A project's `.codeit/settings.json` may set
`model` and nothing else, because it comes with the checkout.

## Traces

Each session leaves two files in `~/.codeit/traces/<year-month>/`:
`*.calls.jsonl` holds every model call in full, as a tape that
[`llm/tape`](../llm/tape) plays back; `*.events.jsonl` holds what the agent
did. The provider key is taken out. Your source code is not.
