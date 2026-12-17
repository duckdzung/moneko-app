# DUC-37 — Local web authentication pilot

This synthetic-only pilot lets a user register, sign in, read their private ledger, and sign out. Registration does not sign the user in. A new ledger is empty and the pilot does not expose any finance writes. The existing default web build and the mock prototype are separate and retain their existing behavior.

## Build and serve

From the repository root with the pinned Node/Yarn toolchain:

```sh
yarn install --frozen-lockfile
yarn build --mode authenticated-pilot --outDir dist-authenticated-pilot
```

Use a fresh output directory you own. Serve the build and proxy `/api/v1/` from the **same HTTPS loopback origin** to the authenticated backend in [the local Compose pilot](../backend/deploy/pilot.md). Set `MONEKO_PILOT_HTTPS_ORIGIN` to that exact browser origin, including a non-default port. Use a local test certificate; do not change the system trust store or expose the test server beyond loopback. Return `Cache-Control: no-store` for the pilot document and do not cache API responses. Preserve the browser's `Origin` header on the proxy; the API validates it on auth requests. `VITE_API_ORIGIN` is not used in this mode.

The browser keeps the Secure HttpOnly session cookie; web code does not read or store it. A previously registered prototype worker is unregistered and the pilot fails closed while that worker still controls the page; reload before entering credentials. The pilot discards its in-memory view before signing out and rechecks the session when a hidden ledger returns. If logout was not confirmed, the ledger stays hidden and the user can explicitly retry. Transport errors do not trigger automatic auth retries.

## Limits

This is not a public deployment or a feature-complete finance app. The browser integration does not approve Funnel, public hosting, real financial data, password recovery, Google sign-in, or a data migration. To roll back, stop serving the pilot build; the existing build modes are unchanged.
