# metabasis

[![Release](https://img.shields.io/github/v/release/woodleighschool/metabasis?display_name=tag&sort=semver)](https://github.com/woodleighschool/metabasis/releases/latest)
[![CI](https://github.com/woodleighschool/metabasis/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/woodleighschool/metabasis/actions/workflows/ci.yaml)
[![Go](https://img.shields.io/github/go-mod/go-version/woodleighschool/metabasis?logo=go)](https://github.com/woodleighschool/metabasis/blob/main/go.mod)
[![Container](https://img.shields.io/badge/container-ghcr.io-2496ED?logo=github&logoColor=white)](https://github.com/orgs/woodleighschool/packages/container/package/metabasis)
[![License](https://img.shields.io/github/license/woodleighschool/metabasis)](https://github.com/woodleighschool/metabasis/blob/main/LICENSE)

> **μετάβασις** (_metábasis_) — “transition; passage across”

Reconciles temporary Microsoft Entra group membership from webhook-driven intents and scheduled transitions.

Accepts a small canonical intent, persists it in PostgreSQL, derives the subject's aggregate temporal state, and applies only the Entra group membership assertions selected by configuration. The scheduler only decides when to recalculate them.

```mermaid
flowchart TD
  subgraph intake["Intent intake"]
    freshservice["Freshservice<br/>travel request"] --> webhook["Intent<br/>webhook"]
    webhook --> intent[("Validate and persist<br/>the intent")]
  end

  intent --> reconcile["Wake the reconciler"]

  subgraph planning["Calculate the current state"]
    reconcile --> identity["Resolve the user and<br/>current group membership"]
    identity --> policy["Apply configured policy<br/>across all current intents"]
    policy --> state{"Aggregate subject state"}

    state -->|No active; at least one pending| pending["Pending<br/>In Australia<br/>Prepare MFA"]
    state -->|At least one active| active["Active<br/>Outside Australia<br/>Allow access and enforce MFA"]
    state -->|All ended or cancelled| settled["Settled<br/>Temporary access no longer required"]

    pending --> assertions["Select explicit present<br/>and absent assertions"]
    active --> assertions
    settled --> assertions
  end

  assertions --> entra["Add missing present groups<br/>Remove current absent groups<br/>Preserve unmentioned groups"]
  entra -->|Success| schedule["Schedule the next<br/>phase transition"]
  entra -->|Graph failure| retry["Persist the error<br/>and retry time"]
  schedule -->|starts_at or ends_at| reconcile
  retry --> reconcile
```

## 🚀 Usage

Download CLI archives for macOS, Linux, or Windows from the [latest release](https://github.com/woodleighschool/metabasis/releases/latest), or use the container `ghcr.io/woodleighschool/metabasis:rolling`.

Start with the example policy and an environment file for its `${...}` values:

```bash
cp config.example.yaml config.yaml
touch .env
```

Fill `.env` with values for the `${...}` names in `config.yaml`. Docker Compose reads this file automatically; export the same values in your shell when using a downloaded binary.

| Command                                             | Behaviour                                   |
| --------------------------------------------------- | ------------------------------------------- |
| `metabasis validate`                                | Validate configuration and exit             |
| `metabasis plan --event request.json`               | Print a read-only plan for one event        |
| `metabasis intents list`                            | Inspect accepted intents                    |
| `metabasis intents delete freshservice SR-12345`    | Delete an intent and reconcile its subject  |
| `metabasis apply --subject student@example.invalid` | Reconcile one stored subject now            |
| `metabasis apply --all`                             | Reconcile every stored subject now          |
| `metabasis run`                                     | Serve webhooks and scheduled reconciliation |

If `config.yaml` is in the current directory, `--config` may be omitted. Multiple `--config` flags apply overlays in order.

### Docker Compose

Start PostgreSQL and the service:

```bash
docker compose up -d
```

Run one command with the same configuration:

```bash
docker compose run --rm metabasis validate
docker compose run --rm \
  --volume "$PWD/request.json:/request.json:ro" \
  metabasis plan --event /request.json
```

Finite commands write their reports to stdout. Slow operations show live progress
on a terminal and occasional milestones on plain stderr. `--no-progress` and
`--json` suppress progress. `NO_COLOR` disables colour. Warnings and command
errors go to stderr. Use `--json` on `validate`, `plan`, `apply` and `intents`
for one complete document.

`plan --event` previews one subject with the event overlaid on stored intents.
It shows the rule, aggregate state, contributing intents, proposed membership
changes, satisfied assertions, preserved memberships and next transition.

`apply` streams completed additions (`+`) and removals (`-`) per subject. If a
write fails, the subject's result includes the error and any remaining writes.
`--subject` explains an unchanged result for that subject. `--all` reconciles
every stored subject and counts unchanged subjects in the totals. Add `-v` or
`--verbose` to list them. JSON includes every subject in the selected scope.

Use `metabasis intents delete freshservice SR-12345 --dry-run` to preview the
remaining policy. Omit `--dry-run` to delete the record and reconcile immediately.
Other active intents still apply. When the last intent goes away, Metabasis
applies the settled policy to the account it managed. Deleting an unprocessed
intent on its own leaves Entra alone.

The deletion commits before Graph writes. If cleanup fails, the command reports
both outcomes and exits nonzero. The service retries the subject. Use
`apply --subject` to retry now. A later webhook can recreate the same intent.
For an upstream cancellation, send `cancelled: true` to retain the record.

`run` writes JSON diagnostic records to stderr. Startup, shutdown and membership
changes use `info`; routine stages and unchanged cycles use `debug`. Configuration
and environment set the threshold; `run --log-level debug|info|warn|error`
overrides it. Cycles continue after failures; `apply` exits unsuccessfully when
its cycle fails.

## ⚙️ Configuration

Configuration is strict. Mappings merge recursively; lists and scalar values replace earlier values. Environment placeholders must occupy a whole YAML value such as `${MICROSOFT_CLIENT_SECRET}`.

Runtime settings resolve from `METABASIS_*` environment variables, then the corresponding YAML value, then the default. Explicit CLI logging flags override the configured log level.

| Environment variable                          | YAML fallback                       | Default  |
| --------------------------------------------- | ----------------------------------- | -------- |
| `METABASIS_LOG_LEVEL`                         | `log_level`                         | `info`   |
| `METABASIS_LISTEN`                            | `listen`                            | `:8080`  |
| `METABASIS_METRICS_LISTEN`                    | `metrics_listen`                    | `:8081`  |
| `METABASIS_DATABASE_URL`                      | `database.url`                      | required |
| `METABASIS_DATABASE_MIN_CONNECTIONS`          | `database.min_connections`          | `0`      |
| `METABASIS_DATABASE_MAX_CONNECTIONS`          | `database.max_connections`          | `10`     |
| `METABASIS_DATABASE_MAX_CONNECTION_LIFETIME`  | `database.max_connection_lifetime`  | `30m`    |
| `METABASIS_DATABASE_MAX_CONNECTION_IDLE_TIME` | `database.max_connection_idle_time` | `5m`     |
| `METABASIS_DATABASE_HEALTH_CHECK_PERIOD`      | `database.health_check_period`      | `1m`     |
| `METABASIS_RECONCILE_POLL_INTERVAL`           | `reconcile.poll_interval`           | `1m`     |
| `METABASIS_RECONCILE_RETRY_INITIAL`           | `reconcile.retry_initial`           | `30s`    |
| `METABASIS_RECONCILE_RETRY_MAX`               | `reconcile.retry_max`               | `15m`    |

## 🪝 Webhook

The canonical webhook body is:

```json
{
  "id": "SR-12345",
  "subject": "student@example.com",
  "starts_at": "2026-09-12T08:00:00+10:00",
  "ends_at": "2026-09-27T18:00:00+10:00",
  "cancelled": false
}
```

Each configured webhook source uses bearer authentication. Repeated `(source, id)` deliveries replace the stored intent and wake reconciliation immediately. If the subject changes, the previous subject is recalculated too. Moving the last intent away from a managed account triggers the same settlement as deletion.

## 🔄 Reconciliation

The first matching CEL rule applies to a subject. The service selects one aggregate state across all known intents: active takes precedence over pending, while settled means every known intent has ended or was cancelled. A subject with no intents has no assertions once settlement succeeds.

After settlement, ended and cancelled trips remain in the intent list. They
no longer trigger membership changes, even if the UPN changes owners.

Metabasis follows the Entra object ID through settlement. Intents under
different names for the same managed account contribute to the same policy.
Prefer the object ID in webhooks. If a UPN changes owners during a trip,
Metabasis refuses to transfer access. Correct or delete the outstanding
intent and resubmit with the intended account's object ID. After a name is
reused, any skipped cleanup remains addressable by the former object ID.

A disabled account uses the settled policy. A missing user clears any previous
failure. The service logs a warning for a missing user with a pending or active
trip. Both cases keep their next intent boundary. If the
account is missing or no rule matches at settlement, the service retains
the binding without retrying. Restore the account or rule, then run
`apply --subject` with the original subject. Membership lookup failures,
missing groups, permission errors and unrecognised responses still fail
reconciliation.

### Upgrading from schema 1

Check unfinished subjects for reassigned UPNs before starting the service.
Schema 1 stored only the submitted name. A past reassignment and a manual
lookup can both leave a row with no intents. Review these accounts too.

```sql
SELECT subject, last_attempt_at, last_error
FROM reconciliation_state r
WHERE last_attempt_at IS NOT NULL
  AND NOT EXISTS (SELECT FROM intents WHERE subject = r.subject);
```

For a confirmed outstanding grant, submit a cancelled intent with the
verified object ID to apply the settled policy.

### Group assertions

`identity.groups` maps provider group IDs to aliases available to CEL and membership assertions. `present` adds a missing membership, `absent` removes an existing membership, and an unmentioned alias is preserved. Writable aliases must resolve to exactly one group ID. Adds are attempted before removals; Graph failures leave the accepted intent intact and persist retry state.

`plan` is read-only. It overlays the supplied event on persisted intents and shows the resolved user, matched rule, aggregate state, intent phases, membership assertions and proposed changes. The next intent boundary triggers recalculation; overlapping intents may keep the aggregate state unchanged.

## 🌐 HTTP

`run` serves configured `/webhooks/...` paths plus:

- `/healthz`
- `/readyz`

The `metrics_listen` address (default `:8081`) serves `/metrics`. It includes standard Go/process metrics and bounded service metrics for build information, webhook results, reconciliation results and duration, current intent phases, failed subjects, due subjects, and database state-collection success.

Database-derived gauges are collected at scrape time. If that query fails, `/metrics` remains available, `metabasis_state_collection_success` is `0`, the stale database gauges are omitted, and the database error is logged.

The CLI can run alongside the service. Deletions, webhook updates and reconciliation are serialized per subject through PostgreSQL advisory locks.

## 🧑‍💻 Development

Mise owns the toolchain and repository checks:

```bash
mise run build
mise run generate
mise run test
mise run test-postgres
mise run lint
mise run fmt-check
```

PostgreSQL tests require `METABASIS_TEST_DATABASE_URL`. Tests use synthetic identities and local HTTP servers; real Graph credentials are not required.

## 📄 License

Licensed under the [Apache License 2.0](LICENSE).
