# ADR-0039: The engine serves its own editor, same origin, token in session storage

- **Status:** Working
- **Confidence:** Medium — built and run in the browser with three people against a real database, every page without a CSP violation; the vendored Flowit is not a release yet, and nobody outside the team has used it
- **Decided:** 2026-12-15
- **Last reviewed:** 2026-12-19
- **Consumers:** an operator running `workflow serve --ui`, the customers and
  authors who use the browser editor, and the Playwright suite under
  `workflow/ui/e2e`
  ([ADR-0038](0038-the-blueprint-is-a-second-projection-of-the-ast-exec-is-the-diagram-data-wires-are-only-what-the-ast-proves.md),
  [ADR-0037](0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md),
  [ADR-0019](0019-a-configurable-service-beside-the-library.md)).

## Context

The Blueprint view needs a browser UI that reads the view, submits edits through
the case flow of ADR-0037, and overlays live state. Three places could hold it:
Flowit's examples, an app of its own, or the engine. Flowit must not know the
engine API, cases, roles or tokens, so an example there is a demo, not a tool.
An own app means a second release rhythm against an API whose blueprint version
moves with the engine, cross-origin tokens and CORS in the engine. The
engine's API already speaks HTTP and bearer tokens.

## Decision

- **`workflow serve --ui` serves the editor at `/ui/`, default off**, like
  `--mcp` (also `WORKFLOW_UI=1`, only roles `all` and `server`). An operator
  turns a web surface on on purpose. The code lives in `workflow/ui`
  (embedded with `go:embed`, plain ES2022, no build step, standard library
  only); the core is untouched and `sandbox` still has no host access.
- **Same origin as the API.** No CORS, no second deploy, and the view and the
  engine that produces it are always the same version, so pins and fields fit.
- **Flowit is vendored as its `dist`**, with `LICENSE`, `SOURCE` (tag and
  commit) and the checksums from Flowit's `dist/integrity.json`; a test checks
  every vendored file against them. Nothing is fetched at build time, so
  `go install` stays reproducible. The build depends on a published Flowit
  release (0.7.0).
- **Sign-in is a pasted token.** It lives in `sessionStorage` (tab lifetime) and
  goes out as `Authorization` on every `fetch`. No cookies (no CSRF), no token
  in a URL (not in logs or referrers), no new session store. The live stream
  is read with `fetch` and a stream reader, because `EventSource` cannot set a
  header. `GET /v1/me` tells the UI the name and roles so it can hide buttons;
  the engine still decides, and a 403 becomes a message.
- **The remaining risk is XSS reading `sessionStorage`.** It is covered by a
  strict CSP (`default-src 'none'; script-src 'self'; style-src 'self';
  connect-src 'self'; frame-ancestors 'none'` and so on, no `'unsafe-inline'`),
  `nosniff`, `Referrer-Policy: no-referrer`, and a test that fails on
  `innerHTML`, `outerHTML`, `insertAdjacentHTML`, `eval` and `new Function` in
  the UI code.
- **`/ui/` needs no token**, as it holds static files and no data, like
  `/healthz`; everything under `/v1` stays bearer. Only `GET` and `HEAD`.
- **The UI adds no authority.** It only calls routes that exist, with the
  caller's own token; the rules of ADR-0037 (the editor does not confirm or
  publish) are enforced by the engine, not by hidden buttons.
- **Browser tests are local.** Playwright lives in `workflow/ui/e2e` with its
  own `package.json`, outside the Go build; CI still tests only `workflow`.

## What it cannot do

- **Single sign-on.** A person pastes a token. SSO or OIDC is a seam for later.
- **Protect a token from script running in the page.** It narrows the
  window (CSP, no HTML sinks); it does not close it.
- **Be developed in the open.** Without a build step the UI is plain files
  and Flowit comes as a bundle, so a change in Flowit means a new vendored
  copy.

## Consequences

**Buys.** One binary with the editor, nothing to host or configure beyond a
flag, and a UI that cannot drift from the engine's formats.

**Costs.** A vendored third-party bundle in the repository to keep in step with
Flowit releases, a web surface with its own header and sink rules to keep, and
Node tooling for the local browser tests.

## What would change our mind

- A product that needs more than this editor (its own navigation, branding,
  other data): then the UI belongs in an app of its own.
- A tenant that requires SSO before it may turn `--ui` on.
- The vendored bundle falling behind Flowit often enough that a build-time fetch
  with a pinned checksum is the lesser cost.

## Cost of change

Low. `/ui` is opt-in and holds no state; the engine routes it uses are the
public API. Moving the UI to its own app means deleting `workflow/ui` and adding
CORS, and the token handling is the part that would change.

## Revisions

- 2026-12-15 — Written before the build (Phase 3.0, PR0), with the Fachkonzept
  [Phase 3](../workflow/fachkonzept-phase-3.md). Status is Exploring (the
  vocabulary has no "Proposed"; this record is a proposal until the build
  ships). It moves to Working when the editor is built and run live.
- 2026-12-19 — Built (Phase 3.5 and 3.6 in one PR). Until Flowit 0.7.0 is
  released, the vendored copy is Flowit `main` after P57; `SOURCE` names the
  commit. The page also works without a secure context (no
  `crypto.randomUUID` needed), but a token crosses plain HTTP there: beyond
  localhost the editor belongs behind TLS. Status stays Exploring until 3.7.
- 2026-12-19 — Released with `workflow/v0.14.0`. Status Working, confidence
  Medium. The bundle is Flowit `main` at 5f024fa (after P57) and not the
  release 0.7.0 this record named: the fields the editor relies on
  (`readonly`, `hint`, `initial`, `valuesInReadonly`) are all in it, and the
  checksums pin it. It is replaced when 0.7.0 is released.
- 2026-12-20 — Frames, and the bundle is the release Flowit 0.7.0 (tag
  `v0.7.0`, 6642ba7; `SOURCE` names both) instead of a `main` commit. The
  editor loads the comment plugin and
  lays out with `layout({direction: 'LR', frameFlow: 'TB', allowReadonly:
  true})`: stages as frames one below the other, the flow inside left to
  right. Frames are readonly like the rest of the graph (the editor's flow is
  always readonly; the plugin then offers no drag, title edit, colour or
  resize). Coverage, the live state and the focus on changed nodes name flow
  ids only, so a frame is never marked or focused. Without changed nodes the
  readable zoom (0.7) now starts top left, at the first frame, instead of in
  the vertical middle of the flow.
