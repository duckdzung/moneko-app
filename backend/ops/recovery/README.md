# Recovery runbook: backup to a fresh volume

DUC-38. Applies to the synthetic Compose pilot. No command here deletes a
volume, overwrites a database, switches the running deployment or touches
tunnel settings.

Rules:

- The source project (`moneko-pilot`) is only **stopped**, **read** with
  `pg_dump`, and **started again**. Its volume is never deleted, so a failed
  run leaves the source as it was.
- A restore goes only to a **separate target project** started from
  `rehearsal.compose.yml`, which has a database and nothing else. The API,
  ingress and tunnel are never started on the target by this runbook.
- `pg_restore` runs without `--clean` and without `--create`, so it fails on a
  database that already has data instead of replacing it.
- No password appears in any command or output. `pg_dump` and `pg_restore` run
  inside the database container over its local socket, which needs none.
- Removing a target is a separate, explicit step at the end, done by a person.

The dump holds every stored value, including password hashes and session
digests. Treat it as secret even for synthetic data.

## Variables

```sh
umask 077                                   # every file below is created 0600
B=/path/to/repo/backend
export MONEKO_PILOT_DB_PASSWORD_FILE=...    # the same value used to start the pilot
export MONEKO_PILOT_DB_DSN_FILE=...         # required for config interpolation only
TGT=moneko-restore-$(date +%Y%m%d-%H%M%S)   # lowercase only; must be new, must start with moneko-restore-
E=/path/outside/repo/backups                # existing directory, not in the repository
S() { docker compose -p moneko-pilot -f "$B/deploy/pilot.compose.yml" "$@"; }
TG() { docker compose -p "$TGT" -f "$B/ops/recovery/rehearsal.compose.yml" "$@"; }
```

`moneko-pilot` is the only source name this runbook accepts. `S` needs the
two variables because Compose interpolates the whole file before `exec`.

Volume names are exact: the source owns `moneko-pilot_pgdata`, the target owns
`${TGT}_pgdata`. Every check below compares a whole name, so a similar name
such as `moneko-pilot_pgdata_old` is never mistaken for either.

## 0. Quiesce: stop writes

Writes must be stopped before the backup, because the dump and the later
fingerprint are two separate reads and share no snapshot.

```sh
docker compose -p moneko-pilot -f "$B/deploy/pilot.compose.yml" ps -a
```

If the output lists a `tunnel` container, Funnel may have been enabled for it.
Stop the tunnel and disable Funnel as described in the deploy procedure before
continuing. This runbook does not do that and has not been run with a tunnel.

```sh
S stop ingress api
S ps --status running          # expect only postgres and collector
```

If the pilot was not running, skip the stops and take the backup as it is.

## 1. Back up

```sh
[[ "$TGT" == moneko-restore-* ]] || { echo refuse; exit 1; }
S exec -T postgres pg_dump -U postgres -d moneko -Fc > "$E/moneko-pilot-$(date +%Y%m%dT%H%M%S).dump"
ls -l "$E"/*.dump              # expect -rw-------
```

If the dump fails, go to step 6 to resume the source. Do not continue.

## 2. Fingerprint of the source

With the API stopped, nothing writes between the dump and this read. Save the
query as `fingerprint.sql` (it holds no data):

```sql
select 'users' t, count(*) n, md5(coalesce(string_agg(x::text, '|' order by x::text), '')) h from users x
union all select 'auth_sessions', count(*), md5(coalesce(string_agg(x::text, '|' order by x::text), '')) from auth_sessions x
union all select 'principals', count(*), md5(coalesce(string_agg(x::text, '|' order by x::text), '')) from principals x
union all select 'ledgers', count(*), md5(coalesce(string_agg(x::text, '|' order by x::text), '')) from ledgers x
union all select 'accounts', count(*), md5(coalesce(string_agg(x::text, '|' order by x::text), '')) from accounts x
union all select 'categories', count(*), md5(coalesce(string_agg(x::text, '|' order by x::text), '')) from categories x
union all select 'entries', count(*), md5(coalesce(string_agg(x::text, '|' order by x::text), '')) from entries x
union all select 'command_receipts', count(*), md5(coalesce(string_agg(x::text, '|' order by x::text), '')) from command_receipts x
order by 1;
```

```sh
S exec -T postgres psql -U postgres -d moneko -At < fingerprint.sql > "$E/source.fingerprint"
```

## 3. Resume the source (no tunnel)

The source can be resumed as soon as step 2 is done; the target does not
depend on it running.

```sh
S up -d --wait api ingress
S ps --status running          # expect postgres, collector, api, ingress and no tunnel
```

Only `api` and `ingress` are named, so a `tunnel` service from the overlay is
not started. Skip this step if the pilot was not running in step 0.

## 4. Check the target is fresh

```sh
TG ps -a -q                                        # must print nothing
docker volume ls -q --filter "name=^${TGT}_pgdata\$"   # must print nothing
docker volume inspect moneko-pilot_pgdata --format '{{.Name}}'   # sanity: the source name is different
```

If either of the first two prints anything, stop. Do not reuse or delete it:
pick a new `TGT`.

## 5. Restore into the fresh target

```sh
TG up -d --wait postgres
TG ps                              # expect one postgres container and no published port
TG exec -T postgres psql -U postgres -d moneko -Atc \
  "select count(*) from information_schema.tables where table_schema='public'"
# expect 0; anything else means the target is not fresh: stop
TG exec -T postgres pg_restore -U postgres -d moneko --exit-on-error --no-owner --no-privileges \
  < "$E/<dump from step 1>.dump"
TG exec -T postgres psql -U postgres -d moneko -At < fingerprint.sql > "$E/target.fingerprint"
cmp "$E/source.fingerprint" "$E/target.fingerprint" && echo FINGERPRINT_MATCH
```

A mismatch means the restore is not proven. Leave the target stopped and keep
the dump; the source is unaffected.

### After the restore

The target now holds a copy of the database and nothing else. Starting an API
against it, or moving the pilot to it, is **not part of this runbook**, has
not been tested, and needs a separate explicit owner decision. The source keeps
serving in the meantime.

## 6. Discard the target (optional, explicit)

```sh
TG down                                   # removes the target's container and network, keeps the volume
docker volume ls -q --filter "name=^${TGT}_pgdata\$"   # read the exact name before the next line
docker volume rm "${TGT}_pgdata"
```

Never type a volume name by hand into the last line. The source volume
`moneko-pilot_pgdata` is never named in a `volume rm` in this runbook.

## Rehearsal

`rehearsal.compose.yml` is the target file. It carries the same pinned image
and volume layout as the pilot database and publishes no port.

Rehearsal record (2026-12-17, Docker 29.8.2, Compose v5.5.0, host macOS
arm64, PostgreSQL 18.7 from the pinned digest). Two generated projects stood in
for source and target, both started from `rehearsal.compose.yml`; the pilot
Compose file itself was not started:

| Step | Command | Result |
| --- | --- | --- |
| Source | `-p moneko-d38src-<id> up -d --wait`, apply `0001_init.sql`, `0002_auth.sql`, insert synthetic rows | healthy, no published port; 40 users, 40 sessions, 40 ledgers, 120 accounts, 1920 categories, 1200 entries |
| Backup | `exec -T postgres pg_dump -U postgres -d moneko -Fc > dump` | exit 0, 45 225 bytes, mode 0600, custom-format v1.16 |
| Source stop | `stop` | container stopped, source volume still listed |
| Fresh checks | `ps -a -q`, `docker volume ls --filter name=^TGT_pgdata$` | both empty before `up` |
| Restore | `up -d --wait`, 0 public tables, `pg_restore --exit-on-error --no-owner --no-privileges` | exit 0 |
| Compare | `cmp source.fingerprint target.fingerprint` | identical for all 8 tables |
| Refused re-restore | same `pg_restore` on the populated target | exit 1 on the first object; fingerprint unchanged |

Static checks on the current `deploy/pilot.compose.yml` (configuration only,
no container started): source volume resolves to `moneko-pilot_pgdata`; the
target volume resolves to `${TGT}_pgdata`; a `POSTGRES_PASSWORD_FILE` database
from the pinned image accepts `pg_dump` and `psql` over the local socket.

Limitations:

- Rehearsal data was inserted with SQL, not through the API, so this proves the
  backup and restore commands on the real schema. No request was made to an API
  after a restore, and no API has been started on a restored target.
- The source in the rehearsal was stopped entirely. The pilot path in steps
  0–3, which keeps `postgres` running and stops only `ingress` and `api`, was
  checked as configuration only.
- Backup taken with the API stopped: anything users wrote before step 0 is in
  the dump; nothing is lost or half-captured from a concurrent write, but the
  pilot is unavailable between steps 0 and 3.
- Not run with a tunnel, Funnel or the overlay file.
- Size (45 KB) and host-local Docker Desktop differ from a server.
- Point-in-time recovery, encryption of the dump at rest and an off-host copy
  are not covered.
