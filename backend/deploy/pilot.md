# Local Compose pilot

Synthetic test data only. This stack runs the authenticated API, not the
existing web prototype or the shared demo ledger. The base Compose file never
starts a public tunnel. Do not use the Tailscale overlay for public traffic
until the ingress, tunnel and storage image findings have been reviewed and
public rollout is explicitly approved.

## Configure and run

From `backend/`, use a private environment file outside the repo that contains
the following settings, not any password or DSN values:

| Setting | Value |
| --- | --- |
| `MONEKO_PILOT_GO_BUILDER` | Reviewed, digest-pinned Go 1.27.5 builder |
| `MONEKO_PILOT_API_RUNTIME` | Reviewed, digest-pinned non-root runtime |
| `MONEKO_PILOT_INGRESS_IMAGE` | Reviewed, digest-pinned Nginx unprivileged image |
| `MONEKO_PILOT_HTTPS_ORIGIN` | Exact HTTPS origin accepted for writes; use `https://pilot.invalid` as an inert local test origin |
| `MONEKO_PILOT_DB_PASSWORD_FILE` | Absolute path to the synthetic PostgreSQL password file |
| `MONEKO_PILOT_DB_DSN_FILE` | Absolute path to a one-line DSN pointing at `postgres:5432`, database `moneko`, with the matching password |
| `MONEKO_PILOT_LOCAL_PORT` | Optional, defaults to `18092` |

Use a directory outside the repo with mode `0700` for the files. The API secret
mount must be readable by container UID `65532`; local Docker Compose can
bind-mount the source file without remapping its ownership. Verify access on
the target host rather than assuming that permissions from Docker Desktop
carry over. Never attach the environment or secret files to a support report.

```sh
docker compose --env-file "$PILOT_ENV" -f deploy/pilot.compose.yml up --build -d --wait
docker compose --env-file "$PILOT_ENV" -f deploy/pilot.compose.yml ps
curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18092/api/v1/ledger
# 401: protected route reached, no authenticated session
```

The loopback listener is HTTP. Real browser session cookies are Secure and
require HTTPS; a loopback smoke with a test client and a synthetic Origin does
not validate a public browser session. Only ingress publishes a host port.
PostgreSQL and Collector have separate internal networks. Collector core
receives OTLP on the telemetry network and writes basic debug output locally.

To stop while keeping the database volume, run the same Compose command with
`stop` instead of `up`. See the [recovery runbook](../ops/recovery/README.md)
to back up and rehearse restoration into a new volume.
