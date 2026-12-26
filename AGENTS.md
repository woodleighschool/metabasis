# AGENTS.md

metabasis reconciles temporary Microsoft Entra group membership from webhook-delivered intents and their scheduled transitions. `run` serves the webhooks and reconciles on schedule; `validate`, `plan`, `apply` and `intents` are one-shot commands. Intents live in PostgreSQL. It ships as CLI archives and a container image.

## Layout

- `cmd/metabasis`: Cobra commands, the `run` loop, terminal progress, reports, signals and exit status. No reconciliation logic.
- `internal/config`: the only loader. Merges config files in order, fills whole-value `${VAR}` placeholders, applies environment overrides, then validates and compiles the CEL rules. Also emits the JSON Schema.
- `internal/app`: builds the store, Graph client and reconciler.
- `internal/intent`: the canonical intent: validation, its phase at a given time, its next transition.
- `internal/store`: PostgreSQL through pgx. Owns intents, per-subject reconciliation state and advisory locks, and embeds the goose migrations.
- `internal/reconcile`: locks a subject, plans, applies the membership changes, then records success or the next retry.
- `internal/planner`: pure. Policy, user, intents and a time in, plan out, no I/O.
- `internal/graph`: Microsoft Graph client. Resolves a user and current memberships; adds and removes group members.
- `internal/httpapi`: webhook intake with bearer authentication, plus `/healthz` and `/readyz`.
- `internal/metrics`: Prometheus recorder, served on its own listener.
- `internal/expression` and `domain`: typed CEL conditions over the directory user.
- `internal/testutil/testdb`: an isolated database per test, behind the `postgres` build tag.

## Contracts

- Accepted intents are the durable input. A repeated `(source, id)` delivery replaces the stored intent and wakes reconciliation.
- A subject has one aggregate state across all its intents: active beats pending, and settled means every intent has ended or been cancelled. A subject without intents has no assertions once its last managed identity has settled. Disabled accounts use settled policy. Missing users are skipped.
- Assertions are explicit: `present` adds a missing membership, `absent` removes an existing one, and unmentioned groups are left alone. Adds run before removals.
- A Graph failure keeps the intent and records a retry time. The scheduler only decides when to recalculate, never what.
- Webhook updates, intent deletions and reconciliation take PostgreSQL advisory locks per subject. Deletion commits before Graph cleanup and schedules a retry in the same transaction.
- `run`, `apply` and `intents delete` apply the embedded migrations. Read-only commands and `--dry-run` do not.
- Transaction, lock, migration and query behaviour is tested against PostgreSQL: `mise run test-postgres` needs `METABASIS_TEST_DATABASE_URL`.
- Metric labels are bounded, and `/metrics` stays up when the database is down.
- The policy is the user's interface: strict, versioned, and mirrored by `metabasis.schema.json`, `config.example.yaml` and the README. Change them with the Go types; `mise run generate` rewrites the schema and CI fails if it is stale.

## Baseline

- Write modern, idiomatic code for the versions this repository pins.
- When this repository has no precedent for something, look at how other `woodleighschool` repositories do it and follow them, so the repos stay consistent.
- Three similar call sites are fine. Add an abstraction when real callers need the variance it provides.
- Operations are idempotent: running one again on the same input changes nothing.
- Check a dependency's API against its pinned version, not from memory.
- Fixtures, examples and docs use invented people, devices, tenants and hosts.

## Go

- golangci-lint is strict: `%w` with `errors.Is`/`As`, no global logger, `Context` log methods where a context is in scope, `context.Context` first, exhaustive enum switches, `t.TempDir` and `t.Context` in tests. A `//nolint` names its linter and gives a reason.
- Settings resolve environment over file over defaults, parsed with `caarlos0/env` into one struct and validated before anything starts.
- Flags carry per-invocation input (`pflag`, Cobra once there are subcommands). Settings belong in configuration.
- Log with `log/slog` through a logger built once and passed down. Logs never share a stream with a command's report.
- Error prefixes name the failed operation: `read config: %w`. Add a sentinel only where a caller branches on it. Map errors to exit status or responses once, at the boundary.
- Concurrent work that can fail uses `errgroup`. Everything stops through the root context on SIGINT or SIGTERM.
- Interfaces belong to the package that consumes them.
- Tests use the standard library and reach external systems through `httptest` servers or small fakes at the client boundary.

## Tooling

- Mise pins the toolchain and linters and defines the tasks. Run Go tools through it: `mise run <task>`, or `mise exec -- go test -race ./internal/... -run Name` for a one-off.
- `format`, `lint-fix` and `test` are the loop. `test` is `go vet` plus race-enabled tests and needs no network or credentials.
- `tidy` after changing imports, `vulncheck` after changing dependencies.
- CI verifies the same things read-only (`fmt-check`, `tidy-check`, `lint`), then tests and builds, so the fixing tasks are enough locally.
- Lefthook runs on commit: it formats staged Go, JSON, YAML and Markdown and lints workflows.
- Release Please owns `CHANGELOG.md` and `.release-please-manifest.json`; Mise owns its lockfiles. Don't edit them by hand.

## Commits and releases

- Commits follow Conventional Commits. A scope names the area: `fix(config): ...`.
- Release Please reads the types. `feat`, `fix`, `perf`, `revert` and any breaking `!` enter the changelog and cut a release. `chore`, `docs`, `style`, `refactor`, `test`, `build` and `ci` do not.
- Merging the release PR tags the version and publishes the release, which triggers the release build.
- The build stamps the version into `main.version` through `-ldflags`. Pushes to `main` publish the `main` image.
