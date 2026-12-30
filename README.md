# metabasis

[![Release](https://img.shields.io/github/v/release/woodleighschool/metabasis?display_name=tag&sort=semver)](https://github.com/woodleighschool/metabasis/releases/latest)
[![CI](https://github.com/woodleighschool/metabasis/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/woodleighschool/metabasis/actions/workflows/ci.yaml)
[![Go](https://img.shields.io/github/go-mod/go-version/woodleighschool/metabasis?logo=go)](https://github.com/woodleighschool/metabasis/blob/main/go.mod)
[![Container](https://img.shields.io/badge/container-ghcr.io-2496ED?logo=github&logoColor=white)](https://github.com/orgs/woodleighschool/packages/container/package/metabasis)
[![License](https://img.shields.io/github/license/woodleighschool/metabasis)](https://github.com/woodleighschool/metabasis/blob/main/LICENSE)

> **μετάβασις** (_metábasis_) — “transition; passage across”

Metabasis schedules temporary changes to Microsoft Entra group membership from webhook requests.

The [example policy](https://github.com/woodleighschool/metabasis/blob/main/config.example.yaml) uses Freshservice travel requests. If 2 trips overlap, the traveller keeps overseas access until both have ended.

## 🚀 Usage

Download a [release](https://github.com/woodleighschool/metabasis/releases/latest) for macOS, Linux or Windows, or use `ghcr.io/woodleighschool/metabasis:rolling`.

### Docker Compose

Use the [Compose example](https://github.com/woodleighschool/metabasis/blob/main/docker-compose.yml) with a test tenant. The service changes Entra group memberships. For [local tests](#-development), mise starts PostgreSQL without tenant access.

Copy the example policy and supply its referenced variables to the Compose process through your secret manager.

```bash
cp config.example.yaml config.yaml
```

For a local image, run `mise run container-build` and set `services.metabasis.image` to `metabasis:local` in `docker-compose.override.yml`.

Compose publishes the webhook at `127.0.0.1:8080` and metrics at `127.0.0.1:8081`. Set `METABASIS_LISTEN` and `METABASIS_METRICS_LISTEN` to the host addresses and ports you need. The container listens on `:8080` and `:8081`.

Compose supplies the database URL. Validate the policy before starting PostgreSQL 19 and the webhook service.

```bash
docker compose run --rm --no-deps metabasis validate
docker compose up -d
```

Save the [webhook body](#-webhook) as `request.json` with a test user's object ID and dates. Once the service has applied the database migrations, preview that request against the stored trips.

```bash
docker compose run --rm \
  --volume "$PWD/request.json:/request.json:ro" \
  metabasis plan --event /request.json
```

### CLI

The binary reads `config.yaml` from the current directory by default. Export the variables in the policy and `METABASIS_DATABASE_URL` before running it.

| Command                                             | Behaviour                                                      |
| --------------------------------------------------- | -------------------------------------------------------------- |
| `metabasis validate`                                | Validate configuration and exit                                |
| `metabasis plan --event request.json`               | Print a read-only plan for one event                           |
| `metabasis intents list`                            | Inspect accepted intents                                       |
| `metabasis intents delete freshservice SR-12345`    | Delete an intent and reconcile its subject                     |
| `metabasis settlements`                             | List subjects and original account IDs awaiting manual cleanup |
| `metabasis apply --subject student@example.invalid` | Reconcile one stored subject now                               |
| `metabasis apply --all`                             | Reconcile every stored subject now                             |
| `metabasis run`                                     | Serve webhooks and scheduled reconciliation                    |

Use `--json` for a single report on stdout. Diagnostics and progress go to stderr. `--no-progress` hides progress and `NO_COLOR` disables colour.

`apply` reports completed additions (`+`) and removals (`-`). On failure it lists the remaining writes. Use `apply --all --verbose` to include unchanged subjects.

## ⚙️ Configuration

Leave `database.url` out of the policy when supplying `METABASIS_DATABASE_URL`. Substitution of placeholders runs before environment overrides.

Repeat `--config` to apply overlays in order. Mappings merge recursively. Lists and scalar values replace earlier values. An environment placeholder must occupy a whole YAML value, e.g. `${MICROSOFT_CLIENT_SECRET}`.

Environment variables override YAML. `--log-level` overrides both for `run`.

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

Send a bearer token to the configured path, e.g. `POST /webhooks/freshservice`. Use the Entra object ID for `subject` when possible.

```json
{
  "id": "SR-12345",
  "subject": "student@example.com",
  "starts_at": "2026-09-12T08:00:00+10:00",
  "ends_at": "2026-09-27T18:00:00+10:00",
  "cancelled": false
}
```

Each request is an intent. Sending the same `(source, id)` again replaces it. If the subject changes, Metabasis recalculates both accounts. Send `cancelled: true` to cancel a trip and keep its record.

## 🔄 Reconciliation

The first matching CEL rule applies. An active trip takes precedence over a pending trip. Once every trip has ended or been cancelled, the settled policy applies. The service recalculates at each start and end time.

`identity.groups` maps group IDs to aliases. Each writable alias must identify 1 group. `present` adds missing memberships and `absent` removes existing ones. Unmentioned groups stay as they are. Additions run first.

### Deleting a Request

Preview the effect with `metabasis intents delete freshservice SR-12345 --dry-run`. Omit `--dry-run` to delete it. Other trips still count. Removing the last request for a managed account applies the settled policy. Deleting an unprocessed request on its own leaves Entra unchanged.

The deletion commits before the Graph writes. If cleanup fails, the command reports both outcomes and exits nonzero. The service retries automatically. Use `apply --subject` to retry now. A later webhook can recreate the request.

### Account Changes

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
the binding without retrying. `metabasis_manual_settlements` counts bindings without a scheduled transition or retry. Run `metabasis settlements` to identify them, even after the last intent is deleted. Restore the account or rule, then run
`apply --subject` with the original subject. Membership lookup failures,
missing groups, permission errors and unrecognised responses still fail
reconciliation.

### Upgrading from Schema 1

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

## 🌐 HTTP

`run` serves the webhook paths, `/healthz` and `/readyz`. The metrics listener serves `/metrics` on port `8081` by default.

If the database query fails, `/metrics` remains available. `metabasis_state_collection_success` drops to `0` and the response omits database gauges until the next successful scrape.

## 🧑‍💻 Development

Run the PostgreSQL suite with synthetic identities and local HTTP servers. The tests create temporary databases. Mise reuses a running PostgreSQL server or starts one for the test run. No Graph credentials are needed.

```bash
mise install
mise run test-postgres
```
