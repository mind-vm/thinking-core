# workflow

A durable workflow engine for agent runs, built on
[River](https://riverqueue.com) and Postgres. A module of its own
(`github.com/mind-vm/thinking-core/workflow`, Go 1.26) so the core and
`ext` never depend on either.

Status: early. `pgstore` is the Postgres implementation of the core's store
seams (step log, sessions, grants, call cache), with a buffered `Phase` the
engine will flush in its own commit transaction. `migrate` applies River's schema and this module's;
`internal/pgtest` gives each test its own migrated database;
`internal/fakellm` is a scripted OpenAI-wire endpoint for driving the loop
without an API key.

## Tests

They need Postgres and skip without it:

```sh
docker run -d --name thinking-core-workflow-pg -e POSTGRES_PASSWORD=postgres -p 55432:5432 postgres:17
export WORKFLOW_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable'
go test -race ./...
```

The URL is an admin connection: each test creates and drops a database of
its own from a migrated template.
