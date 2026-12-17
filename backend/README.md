# Moneko backend — local ledger API

The default demo is a synthetic, loopback-only PostgreSQL ledger spike. It proves one durable slice of
`docs/backend-design.md`: **read snapshot → create one transfer with a fee → read
it back after an API restart**. It is not a production API.

- **Implemented:** `GET /api/v1/ledger`, `POST /api/v1/ledger/commands` with only
  `transaction.save` for a new `transfer`.
- **Not implemented:** every other ledger command, edits, deletion, recurrence,
  budgets, scheduler, CORS, pagination.
- **No real data.** The only credentials are public synthetic ones for the
  disposable loopback database.
- **No remote access in demo mode.** Demo has no authentication. The server refuses to bind to
  anything but a numeric loopback address, and the demo identity is a constant.
  There is no environment variable, header or flag that selects a principal;
  synthetic principals exist only in test constructors.

### Authenticated local mode (DUC-37)

Use a separate disposable PostgreSQL database, `MONEKO_MODE=auth`, and
`MONEKO_PUBLIC_ORIGIN` set to the exact HTTPS origin used by the client. The
application still binds to numeric loopback. Auth mode never seeds the demo
identity or serves its ledger.

- `POST /api/v1/auth/register` accepts `{"username":"…","password":"…"}` and
  provisions a private, initially empty ledger. Registering does not sign in.
- `POST /api/v1/auth/login` accepts the same shape and sets a secure,
  HttpOnly session cookie. `POST /api/v1/auth/logout` revokes the session.
- Every authenticated-mode write requires an `Origin` matching the configured
  HTTPS origin. Ledger reads and writes use the session owner, never a
  request-supplied ledger ID. The existing web client is not integrated.
- Signup and login are rate-limited per process and socket peer. The app does
  not trust forwarded IP headers. Public ingress needs its own abuse controls.
- The credential adapter uses the existing PostgreSQL pool directly so GORM
  query logging cannot include password hashes or session digests. Ledger
  persistence and migrations still use GORM.

For the auth-only stack, see the [local Compose pilot](deploy/pilot.md).
Public ingress remains disabled pending image review. Use synthetic
credentials only. Do not expose the demo API publicly.

## Pins (exercised by the isolated compatibility check, 2026-12-16)

| Component | Pin |
| --- | --- |
| Go toolchain | `go1.27.5` (pinned as `toolchain go1.27.5` in `go.mod`; not the host default, see below) |
| Gin | `v1.12.0` |
| GORM / PostgreSQL driver / pgx | `v1.31.2` / `v1.6.3` / `v5.10.0` |
| OpenTelemetry Go SDK, exporters, `otel/metric`, `otel/trace` | `v1.48.0` (direct pins in `go.mod`; implementation in `internal/telemetry`) |
| PostgreSQL image | `postgres:18-alpine@sha256:5a7b763f3942d5a6fb42d1d966db8b86de69dfb6ebe7a95670231bc110622a9d` |
| Collector Contrib image | `otel/opentelemetry-collector-contrib:0.139.0@sha256:faf125d656fa47cea568b2f3b4494efd2525083bc75c1e96038bc23f05cd68fd` (standalone demo only; the Compose pilot uses Collector core) |

Approved security updates since the original smoke include `quic-go v0.59.1`
for [GO-2026-5676](https://pkg.go.dev/vuln/GO-2026-5676) and `x/net v0.64.0`
with its required `x/crypto v0.60.0`.

## Layout (Clean Architecture, dependency rule only)

```text
cmd/moneko-api                  wiring: config guard, pool, migrate, seed, http.Server
internal/adapters/httpapi       Gin router, strict JSON, draft headers   → usecase
internal/adapters/postgres      GORM/SQL, ledger lock, migrations, seed  → usecase
internal/ledger/usecase         command flow, revision precondition, idempotency
internal/ledger/domain          pure rules: VND bounds, dates, transfer, balances
internal/telemetry              owned by a separate lane (OTel wiring)
```

`domain` and `usecase` import no Gin, GORM or telemetry SDK. They receive
`context.Context` from the request; telemetry stays outside them.

## Setup

Requires Docker. No root repository files, lockfile or host Go are changed.
The pinned Go toolchain lives outside the repository; set `GOROOT` to it, e.g.:

```sh
export GOROOT=/path/to/go1.27.5
export PATH="$GOROOT/bin:$PATH"
go version            # go version go1.27.5 darwin/arm64
```

### 1. Disposable database (loopback only)

```sh
cd backend
docker compose -f deploy/docker-compose.yml -p moneko-duc35 up -d --wait
docker ps --filter name=moneko-duc35 --format '{{.Names}} {{.Status}} {{.Ports}}'
# moneko-duc35-postgres-1 ... 127.0.0.1:15432->5432/tcp   (never 0.0.0.0)
```

Rollback / cleanup (destroys only the disposable volume):

```sh
docker compose -f deploy/docker-compose.yml -p moneko-duc35 down -v
```

### 2. Run the API

```sh
cd backend
export MONEKO_DB_DSN='host=127.0.0.1 port=15432 user=postgres password=synth dbname=duc35 sslmode=disable'
export MONEKO_LISTEN_ADDR=127.0.0.1:18080      # default; must be numeric loopback
go run ./cmd/moneko-api
```

Startup applies versioned SQL migrations once, seeds the synthetic ledger for
the fixed local demo owner (idempotent), then serves. The DSN is never logged;
startup failures log only a stage and a static hint.

### 3. Exercise the slice

```sh
B=http://127.0.0.1:18080/api/v1
curl -s $B/ledger                                   # snapshot, revision 0
curl -s $B/ledger/commands -H 'Content-Type: application/json' \
  -H 'X-Expected-Revision: 0' -H 'Idempotency-Key: demo-1' --data-binary '{
  "type":"transaction.save","id":"tx-demo-1",
  "draft":{"kind":"transfer","amount":100000,"account":"bank-1","target":"wallet-1",
           "category":"","date":"2026-12-16","fee":5000,"feeCategory":"e101","note":"Nạp ví"}}'
# Repeat the same request: byte-identical reply, nothing re-executed.
# Restart the process, GET again: identical bytes for the same revision.
```

## Commands

| Check | Command (from `backend/`) | Covers |
| --- | --- | --- |
| Build | `go build ./...` | compiles |
| Vet | `go vet ./...` | static checks |
| Unit | `go test -count=1 ./...` | domain, use case, HTTP; DB tests **skip** without the DSN |
| Race | `go test -race -count=1 ./...` | same, with the race detector |
| PostgreSQL integration | `MONEKO_TEST_DSN='host=127.0.0.1 port=15432 user=postgres password=synth dbname=duc35 sslmode=disable' go test -count=1 -v ./internal/adapters/postgres` | migration, seed, restart, rollback, lost reply, lock, isolation, business day |
| Race + PostgreSQL | same as above with `-race` | lock test under the race detector |
| Vulnerabilities | `govulncheck ./...` | separate gate; needs network access to the vulnerability database |

A unit-only run reports the DB package as `ok` with skipped tests. Pass `-v` and
look for `set MONEKO_TEST_DSN` skips: a unit-only pass is **not** database
coverage.

## Contract

Baseline: `GET /api/v1/ledger` and `POST /api/v1/ledger/commands` as in
`src/api/contracts.ts`. Status mapping: success `200`; `400 INVALID_BODY`,
`404 NOT_FOUND`, `409 CONFLICT`, `422 VALIDATION_FAILED` with the
`{"ok":false,"error":{"code","message"}}` envelope. Any other status is an
uncertain write for the client.

### Strict JSON

- Exactly one JSON value, `Content-Type: application/json`, at most 256 KiB.
- Unknown members, duplicate members, case-insensitive names and invalid UTF-8 are rejected (`encoding/json/v2`).
- Money is decoded into `int64` only: `1.0`, `1e5`, `"1"`, `null`, missing and
  values beyond the client's safe integer are `400`. `fee: 0` and `note: ""`
  are valid explicit values.
- Unsupported but well-formed commands (other `type`, an edit with
  `originalId`, other `kind`) are `422`: a definitive rejection, never a write.

### Isolated draft extension (not sent by the shipped client)

| Header | Behavior |
| --- | --- |
| `X-Expected-Revision: <int>` | Rejects with `409 CONFLICT` when the stored revision differs. |
| `Idempotency-Key: <1–128 printable ASCII>` | Ledger-scoped. A known key replays the stored reply byte-for-byte without re-executing, even with a stale revision. The same key with a different command is `409` with no write. |
| `X-Moneko-Conflict` (response) | `revision` or `idempotency-key`. |

There is no automatic retry anywhere: not in the server, and the client is unchanged.

## Design decisions in this spike

- **One transaction per command.** Receipt lookup, revision check, validation,
  the entry, the new revision and the receipt run in one PostgreSQL transaction
  that first locks the ledger row with `SELECT … FOR UPDATE`. Success is
  returned only after that transaction commits.
- **Business day is stored with the ledger and written by each commit** (the
  Asia/Ho_Chi_Minh date of the command's clock). Reads never write. Therefore
  the same revision always serializes identically, across a day rollover and
  across a restart. Day rollover without a write does not create a revision.
- **Consistent reads.** `GET` uses one `REPEATABLE READ READ ONLY` transaction;
  ordering is fixed (accounts by serial, categories in fixture order, balances
  in account order). Rows follow the persisted order: date descending, then
  `created_at` descending, then id ascending. A command response is built from
  that same persisted read inside its transaction, so the response and every
  later read of the same revision are byte-identical, including tied
  timestamps.
- **Balances and totals are derived**, never stored as a writable cache. The
  approved VND exposure bound (`safeLedger`) is ported.
- **Uncertain commits are reported as such.** An error after the commit was
  requested (for example a lost acknowledgement) surfaces as `500`; the server
  never retries, and the caller reconciles with the same idempotency key.
- **Ownership is enforced twice.** Every query is scoped by the caller's
  ledger id, and composite foreign keys `(ledger_id, …)` stop a cross-ledger
  link even if a query forgot the filter. Constraints do not authorize access.
- **Faults and identities are test-only.** Forced failures and the concurrency
  barrier are unexported fields set by in-package tests; identities are
  injected through `httpapi.Identity` in tests only.

## Observability

`telemetry.Setup` always runs, with or without export, so every application log
line is JSON with `trace_id`/`span_id`. Startup is synchronous: configuration,
`telemetry.Setup` (it never dials), database open, migration and seed.

- **Export is optional.** `MONEKO_OTLP_ENDPOINT` must be a numeric loopback
  `host:port` such as `127.0.0.1:14317`; anything else (a hostname, another
  address) is refused at startup. Unset means nothing leaves the process.
- **Collector (optional profile):** `docker compose -f deploy/docker-compose.yml -p moneko-duc35 --profile telemetry up -d`,
  then start the API with `MONEKO_OTLP_ENDPOINT=127.0.0.1:14317`. The Collector
  runs only on the loopback port and is not started without the profile.
- **Spans:** HTTP server span → ledger command (`transaction.save`,
  `snapshot.read`) → database transaction (`ledger.write`, `snapshot.read`,
  with a lock event). The command span opens before the body is parsed and its
  name is static.
- **Outcome codes** (one classification drives the log line and the metrics):
  `ok`, `rejected`, `conflict`, `commit_uncertain`, `dependency_failed`,
  `invalid_request`. A commit whose acknowledgement was lost is
  `commit_uncertain`; the server never retries.
- **Database transactions** report `committed` only after GORM returns nil,
  `rolled_back` when the use-case callback errored, and `failed` for begin or
  commit errors. The test-only `failAfterCommit` fault is recorded as
  `committed` (it did commit) and reported to the client as `commit_uncertain`.
- **Pool gauges** are sampled every 10 s for the one ledger pool.
- **Shutdown:** drain HTTP → stop sampling → close the SQL pool → flush
  telemetry (5 s bound). A flush failure is logged by error type only.
- **Not recorded:** SQL text or arguments, DSN, ledger or principal identity,
  payloads, notes, amounts. Startup failures log only a stage and static hint.

An unrouted request (404) is logged with outcome `unclassified`, which is the
middleware's behaviour for requests no handler classified.

## Known limits and open decisions

- No authentication, HTTPS, CORS or remote use. A real identity provider and a
  reviewed contract are required before anyone connects from another machine.
- `rules` and `budgets` are always empty: there is no scheduler, so the three
  sample rules of the web seed are not ported.
- Replaying a key returns the stored snapshot of that revision. If the ledger
  has advanced since, that snapshot is older than the client's; the shipped
  client rejects older revisions. The replay shape needs a contract decision.
- Copy for stale revision, key reuse and unsupported commands is new and
  unreviewed. Unsupported-command status (`422`) is a spike choice.
- Seed rows and created rows share one wire key order; the mock emits seed rows
  in a slightly different order. The client does not depend on key order.
- `created_at` (database clock) breaks ties between rows of one date. Rows of
  one date from different transactions therefore depend on that clock.
- The business day changes only when a write commits; a day rollover without a
  write leaves the snapshot as it is. There is no scheduler to advance it.
- The server applies the client's safe-integer bound to each amount and to
  amount + fee; aggregates use the approved ledger exposure bound.
- The idempotency fingerprint is a hash of the decoded command fields. The same
  command with different JSON formatting or key order replays; any field
  difference is a key conflict.
- The toolchain is not pinned in `go.mod` (`go 1.27` only) and Linux/CI
  compatibility of this module has not been verified.
- `govulncheck`, web gates and the full repository suite were not run for this
  lane; they are separate merge gates.
