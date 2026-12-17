import test from 'node:test';
import assert from 'node:assert/strict';
import {
  createPilotAuthClient,
  PilotAuthError,
  PILOT_AUTH_PATHS,
} from '../.test-build/api/pilot-auth.js';
import { ApiClientError } from '../.test-build/api/client.js';
import { isLedgerSnapshot } from '../.test-build/api/validation.js';
import { createMockLedgerStore } from '../.test-build/mocks/ledger-store.js';

const origin = 'https://app.example.invalid';
const credentials = { username: 'pilot_user', password: 'synthetic-password-000' };
const json = (body, status = 200) =>
  Response.json(body, { status, headers: { 'content-type': 'application/json' } });
const empty = (status = 200) => new Response(null, { status });
const envelope = (status, code) =>
  json({ ok: false, error: { code, message: 'Server text that must not be echoed' } }, status);
const client = (fetchImpl, options = {}) =>
  createPilotAuthClient({ origin, fetchImpl, ...options });
// Records what the browser would be asked to dispatch, then answers like the backend.
const server =
  (handler, seen = []) =>
  async (req, init) => {
    seen.push({
      url: req.url,
      method: req.method,
      credentials: req.credentials,
      redirect: req.redirect,
      body: await req.text(),
      init,
    });
    return handler(req, seen.length);
  };
const fails =
  (code, status, uncertain = false) =>
  e =>
    e instanceof PilotAuthError &&
    e.code === code &&
    e.status === status &&
    e.uncertain === uncertain;

test('DUC-37 pilot: fail closed without an HTTPS same-origin origin', () => {
  for (const bad of [
    undefined,
    '',
    'http://localhost:5173',
    'null',
    'https://user:pass@app.example.invalid',
    'https://app.example.invalid/path',
    'ftp://app.example.invalid',
  ])
    assert.throws(() => createPilotAuthClient({ origin: bad }), fails('CONFIG'), String(bad));
  assert.equal(PILOT_AUTH_PATHS.login, '/api/v1/auth/login');
});
test('DUC-37 pilot: a browser page cannot be overridden to another API origin', async () => {
  globalThis.location = { origin: 'https://page.example.invalid' };
  try {
    assert.throws(
      () => createPilotAuthClient({ origin: 'https://evil.example.invalid' }),
      fails('CONFIG')
    );
    assert.throws(
      () => createPilotAuthClient({ origin: 'http://page.example.invalid' }),
      fails('CONFIG')
    );
    let calls = 0;
    const page = await createPilotAuthClient({
      origin: 'https://page.example.invalid',
      fetchImpl: async () => {
        calls++;
        return json({ ok: true });
      },
    }).logout();
    assert.equal(page, undefined);
    assert.equal(calls, 1);
    await createPilotAuthClient({
      fetchImpl: async () => {
        calls++;
        return json({ ok: true });
      },
    }).logout();
    assert.equal(calls, 2);
  } finally {
    delete globalThis.location;
  }
});
test('DUC-37 pilot: same-origin session cookie, no redirects, no retries, no finance surface', async () => {
  const snapshot = createMockLedgerStore(() => Date.parse('2026-12-04T05:00:00Z')).read();
  const seen = [];
  let reads = 0;
  const c = client(
    server(async req => {
      if (req.method === 'GET') {
        reads++;
        return json(snapshot);
      }
      if (req.url.endsWith('/login')) return json({ ok: true, expiresAt: '2026-12-18T05:00:00Z' });
      if (req.url.endsWith('/logout')) return json({ ok: true });
      return json({ ok: true, username: 'pilot_user' }, 201);
    }, seen)
  );
  assert.deepEqual(Object.keys(c).sort(), ['login', 'logout', 'read', 'register']);
  await c.register(credentials);
  await c.login(credentials);
  assert.equal(isLedgerSnapshot(await c.read()), true);
  await c.logout();
  assert.deepEqual(
    seen.map(s => s.method + ' ' + s.url.slice(origin.length)),
    [
      'POST /api/v1/auth/register',
      'POST /api/v1/auth/login',
      'GET /api/v1/ledger',
      'POST /api/v1/auth/logout',
    ]
  );
  for (const s of seen) {
    assert.equal(s.credentials, 'same-origin');
    assert.equal(s.redirect, 'error');
  }
  assert.deepEqual(JSON.parse(seen[0].body), credentials);
  assert.equal(seen[3].body, '');
  assert.equal(reads, 1);
});
test('DUC-37 pilot: auth-required read is ApiClientError 401; server failures keep their status', async () => {
  await assert.rejects(
    client(async () => envelope(401, 'UNAUTHORIZED')).read(),
    e => e instanceof ApiClientError && e.status === 401
  );
  await assert.rejects(
    client(async () => json({ version: 'v1' })).read(),
    e => e instanceof ApiClientError && e.code === 'INVALID_RESPONSE'
  );
  await assert.rejects(
    client(async () => {
      throw new TypeError('fetch failed');
    }).read(),
    e => e instanceof ApiClientError && e.code === 'NETWORK'
  );
});
test('DUC-37 pilot: strict business mapping for register and login', async () => {
  const cases = [
    ['register', 409, 'CONFLICT', 'USERNAME_TAKEN', false],
    ['register', 422, 'VALIDATION_FAILED', 'VALIDATION_FAILED', false],
    ['register', 400, 'INVALID_BODY', 'INVALID_BODY', false],
    ['register', 403, 'FORBIDDEN', 'FORBIDDEN', false],
    ['register', 429, 'RATE_LIMITED', 'RATE_LIMITED', false],
    ['register', 503, 'BUSY', 'BUSY', false],
    ['register', 500, 'INTERNAL', 'SERVER', true],
    ['login', 401, 'UNAUTHORIZED', 'INVALID_CREDENTIALS', false],
    ['login', 400, 'INVALID_BODY', 'INVALID_BODY', false],
    ['login', 403, 'FORBIDDEN', 'FORBIDDEN', false],
    // Outside the contract: never dressed up as a business answer.
    ['register', 401, 'UNAUTHORIZED', 'INVALID_RESPONSE', true],
    ['login', 409, 'CONFLICT', 'INVALID_RESPONSE', true],
    ['register', 404, 'NOT_FOUND', 'INVALID_RESPONSE', true],
    ['login', 502, 'BAD_GATEWAY', 'INVALID_RESPONSE', true],
    ['login', 401, 'INTERNAL', 'INVALID_RESPONSE', true],
    ['login', 429, 'RATE_LIMITED', 'RATE_LIMITED', false],
  ];
  for (const [method, status, code, expected, uncertain] of cases) {
    const c = client(async () => (status === 502 ? empty(status) : envelope(status, code)));
    await assert.rejects(
      c[method](credentials),
      fails(expected, status, uncertain),
      `${method} ${status} ${code}`
    );
  }
  for (const body of [
    { ok: false },
    { ok: false, error: { code: 'UNAUTHORIZED' } },
    { ok: false, error: { code: 'UNAUTHORIZED', message: 'x', token: 'leak' } },
    { ok: true },
    { ok: false, error: { code: 'UNAUTHORIZED', message: 'x' }, data: {} },
    { ok: false, error: { code: 'constructor', message: 'x' } },
  ]) {
    await assert.rejects(
      client(async () => json(body, 401)).login(credentials),
      fails('INVALID_RESPONSE', 401, true)
    );
  }
  await assert.rejects(
    client(async () => json({ ok: true, expiresAt: '2026-12-18T05:00:00Z' }, 201)).login(
      credentials
    ),
    fails('INVALID_RESPONSE', 201, true)
  );
  await assert.rejects(
    client(async () => json({ ok: true, username: 'pilot_user', token: 'x' }, 201)).register(
      credentials
    ),
    fails('INVALID_RESPONSE', 201, true)
  );
  const error = await client(async () => envelope(401, 'UNAUTHORIZED'))
    .login(credentials)
    .catch(e => e);
  assert.equal(/echo/.test(error.message), false);
  assert.equal(JSON.stringify(error).includes(credentials.password), false);
});
test('DUC-37 pilot: logout is confirmed only by 200 {ok:true}', async () => {
  let calls = 0;
  await assert.rejects(
    client(async () => {
      calls++;
      return empty(204);
    }).logout(),
    fails('INVALID_RESPONSE', 204, true)
  );
  await assert.rejects(
    client(
      async () =>
        new Response(null, { status: 204, headers: { 'content-type': 'application/json' } })
    ).logout(),
    fails('INVALID_RESPONSE', 204, true)
  );
  await assert.rejects(
    client(async () => new Response('ok', { status: 200 })).logout(),
    fails('INVALID_RESPONSE', 200, true)
  );
  await assert.rejects(
    client(async () => empty(200)).logout(),
    fails('INVALID_RESPONSE', 200, true)
  );
  await assert.rejects(
    client(async () => json({ ok: true, token: 'x' })).logout(),
    fails('INVALID_RESPONSE', 200, true)
  );
  await assert.rejects(
    client(async () => json({ ok: false })).logout(),
    fails('INVALID_RESPONSE', 200, true)
  );
  await assert.rejects(
    client(async () => envelope(500, 'INTERNAL')).logout(),
    fails('SERVER', 500, true)
  );
  await assert.rejects(
    client(async () => envelope(403, 'FORBIDDEN')).logout(),
    fails('FORBIDDEN', 403, false)
  );
  await assert.rejects(
    client(async () => envelope(401, 'UNAUTHORIZED')).logout(),
    fails('INVALID_RESPONSE', 401, true)
  );
  await client(async () => json({ ok: true })).logout();
  await client(async () => {
    calls++;
    throw new TypeError('redirect');
  })
    .logout()
    .catch(error => assert.equal(error.uncertain, true));
  assert.equal(calls, 2); // one dispatch per call: no automatic retry
});
test('DUC-37 pilot: uncertain outcome on lost responses, invalid input never dispatched', async () => {
  const inFlight = new AbortController();
  let sent = 0;
  const lost = client(
    async (req, { signal }) =>
      new Promise((_r, reject) => {
        sent++;
        signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), {
          once: true,
        });
      })
  ).login(credentials, inFlight.signal);
  await new Promise(resolve => setImmediate(resolve));
  inFlight.abort();
  // Dispatched, then lost: the session outcome is unknown.
  await assert.rejects(lost, fails('ABORTED', undefined, true));
  assert.equal(sent, 1);
  const controller = new AbortController();
  controller.abort();
  let calls = 0;
  await assert.rejects(
    client(async () => {
      calls++;
      return json({ ok: true });
    }).logout(controller.signal),
    fails('ABORTED', undefined, false)
  );
  for (const bad of [
    { username: '', password: 'synthetic-password-000' },
    { username: 'pilot_user', password: '' },
    null,
    'secret-value',
  ]) {
    const error = await client(async () => {
      calls++;
      return json({ ok: true });
    })
      .login(bad)
      .catch(e => e);
    assert.equal(error instanceof PilotAuthError && error.code, 'INVALID_REQUEST');
    assert.equal(String(error.message).includes('secret-value'), false);
  }
  assert.equal(calls, 0);
  // Backend bound: an auth body over 8 KiB is refused before dispatch.
  await assert.rejects(
    client(async () => {
      calls++;
      return json({ ok: true });
    }).login({ username: 'pilot_user', password: 'x'.repeat(9000) }),
    fails('INVALID_REQUEST')
  );
  assert.equal(calls, 0);
});
