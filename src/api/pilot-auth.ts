// DUC-37 web authentication pilot. Same-origin HTTPS only: the session is a Secure
// HttpOnly cookie the browser holds; nothing here stores, logs or returns it.
import { ApiClientError, createApiTransport } from './client.js';
import { API_PATHS } from './contracts.js';
import type { LedgerSnapshot } from './contracts.js';
import { isLedgerSnapshot } from './validation.js';

export const PILOT_AUTH_PATHS = {
  register: '/api/v1/auth/register',
  login: '/api/v1/auth/login',
  logout: '/api/v1/auth/logout',
} as const;

// Stable codes for business responses. Messages are static Vietnamese copy: server text is never echoed.
export type PilotAuthCode =
  | 'CONFIG'
  | 'INVALID_REQUEST'
  | 'INVALID_CREDENTIALS'
  | 'VALIDATION_FAILED'
  | 'USERNAME_TAKEN'
  | 'INVALID_BODY'
  | 'FORBIDDEN'
  | 'NOT_FOUND'
  | 'RATE_LIMITED'
  | 'BUSY'
  | 'SERVER'
  | 'INVALID_RESPONSE'
  | 'NETWORK'
  | 'TIMEOUT'
  | 'ABORTED';

// `uncertain`: the request reached (or may have reached) the server and its effect is
// unknown: lost response, a status or body outside the backend contract, or a
// server failure. Only an exact backend envelope with a definite code is certain.
// On `uncertain` never announce success and never retry automatically.
export class PilotAuthError extends Error {
  constructor(
    readonly code: PilotAuthCode,
    message: string,
    readonly status?: number,
    readonly uncertain = false
  ) {
    super(message);
    this.name = 'PilotAuthError';
  }
}

export type PilotAuthCredentials = { username: string; password: string };
export type PilotAuthClient = {
  // Auth-required is ApiClientError with status 401; other failures are ApiClientError.
  read(signal?: AbortSignal): Promise<LedgerSnapshot>;
  register(credentials: PilotAuthCredentials, signal?: AbortSignal): Promise<void>;
  login(credentials: PilotAuthCredentials, signal?: AbortSignal): Promise<void>;
  logout(signal?: AbortSignal): Promise<void>;
};
export type PilotAuthOptions = { origin?: string; fetchImpl?: typeof fetch };

const messages: Record<PilotAuthCode, string> = {
  CONFIG: 'Chế độ thí điểm chỉ chạy trên HTTPS cùng nguồn với API.',
  INVALID_REQUEST: 'Dữ liệu yêu cầu không hợp lệ.',
  INVALID_CREDENTIALS: 'Tên đăng nhập hoặc mật khẩu không đúng.',
  VALIDATION_FAILED:
    'Tên đăng nhập phải dài 3–32 ký tự, chỉ gồm chữ cái tiếng Anh, số và dấu gạch dưới. Mật khẩu phải có ít nhất 15 ký tự.',
  USERNAME_TAKEN: 'Tên đăng nhập đã được sử dụng.',
  INVALID_BODY: 'Dữ liệu yêu cầu không hợp lệ.',
  FORBIDDEN: 'Yêu cầu không đến từ nguồn hợp lệ.',
  NOT_FOUND: 'Không tìm thấy dữ liệu.',
  RATE_LIMITED: 'Quá nhiều yêu cầu. Hãy thử lại sau.',
  BUSY: 'Hệ thống đang bận. Hãy thử lại sau.',
  SERVER: 'Yêu cầu API không thành công.',
  INVALID_RESPONSE: 'Phản hồi API không hợp lệ.',
  NETWORK: 'Không thể kết nối API.',
  TIMEOUT: 'Yêu cầu API quá thời gian.',
  ABORTED: 'Đã hủy yêu cầu.',
};

const business: Record<string, PilotAuthCode> = {
  '400 INVALID_BODY': 'INVALID_BODY',
  '401 UNAUTHORIZED': 'INVALID_CREDENTIALS',
  '403 FORBIDDEN': 'FORBIDDEN',
  '404 NOT_FOUND': 'NOT_FOUND',
  '409 CONFLICT': 'USERNAME_TAKEN',
  '422 VALIDATION_FAILED': 'VALIDATION_FAILED',
  '429 RATE_LIMITED': 'RATE_LIMITED',
  '500 INTERNAL': 'SERVER',
  '503 BUSY': 'BUSY',
};
type Kind = 'register' | 'login' | 'logout';
const routes: Record<Kind, { path: string; statuses: readonly number[]; ok: number }> = {
  register: {
    path: PILOT_AUTH_PATHS.register,
    statuses: [201, 400, 403, 409, 422, 429, 500, 503],
    ok: 201,
  },
  login: { path: PILOT_AUTH_PATHS.login, statuses: [200, 400, 401, 403, 429, 500, 503], ok: 200 },
  logout: { path: PILOT_AUTH_PATHS.logout, statuses: [200, 403, 500], ok: 200 },
};

function record(value: unknown): value is Record<string, unknown> {
  return (
    typeof value === 'object' &&
    value !== null &&
    !Array.isArray(value) &&
    [Object.prototype, null].includes(Object.getPrototypeOf(value))
  );
}
function hasKeys(value: Record<string, unknown>, keys: readonly string[]) {
  return (
    Object.keys(value).length === keys.length &&
    keys.every(key => Object.prototype.hasOwnProperty.call(value, key))
  );
}
// Success bodies are exact. A missing or different body (e.g. a cleared 204) is not a confirmed result.
function success(kind: Kind, body: unknown, status: number) {
  if (!record(body) || status !== routes[kind].ok || body.ok !== true) return false;
  if (kind === 'register')
    return hasKeys(body, ['ok', 'username']) && typeof body.username === 'string';
  if (kind === 'login')
    return hasKeys(body, ['ok', 'expiresAt']) && typeof body.expiresAt === 'string';
  return hasKeys(body, ['ok']);
}

type Outcome =
  | { kind: 'ok' }
  | { kind: 'business'; code: PilotAuthCode; status: number }
  | { kind: 'invalid'; status: number };
// Exact v1 error envelope: {ok:false, error:{code,message}} and nothing else.
function failure(body: unknown): body is { error: { code: string; message: string } } {
  return (
    record(body) &&
    body.ok === false &&
    hasKeys(body, ['ok', 'error']) &&
    record(body.error) &&
    hasKeys(body.error, ['code', 'message']) &&
    typeof body.error.code === 'string' &&
    typeof body.error.message === 'string'
  );
}

export function createPilotAuthClient(options: PilotAuthOptions = {}): PilotAuthClient {
  const page = globalThis.location?.origin;
  const origin = options.origin ?? page ?? '';
  const request = (() => {
    try {
      // In a browser the API is exactly the page origin; `origin` is only a seam where no page exists (Node tests).
      if (!origin.startsWith('https://') || (page !== undefined && origin !== page))
        throw new PilotAuthError('CONFIG', messages.CONFIG);
      return createApiTransport({
        origin,
        credentials: 'same-origin',
        fetchImpl: options.fetchImpl,
        maxRequestBytes: 8 * 1024,
      });
    } catch (error) {
      if (error instanceof PilotAuthError) throw error;
      throw new PilotAuthError('CONFIG', messages.CONFIG);
    }
  })();

  async function mutate(
    kind: Kind,
    credentials: PilotAuthCredentials | undefined,
    signal?: AbortSignal
  ): Promise<void> {
    const route = routes[kind];
    try {
      const outcome = await request(
        {
          method: 'POST',
          path: route.path,
          write: true,
          statuses: route.statuses,
          body: () => {
            if (kind === 'logout') return undefined; // logout carries no body
            if (typeof credentials !== 'object' || !credentials)
              throw new ApiClientError('INVALID_REQUEST', messages.INVALID_REQUEST);
            const { username, password } = credentials;
            if (
              typeof username !== 'string' ||
              !username ||
              typeof password !== 'string' ||
              !password
            )
              throw new ApiClientError('INVALID_REQUEST', messages.INVALID_REQUEST);
            return JSON.stringify({ username, password });
          },
        },
        (body, status): Outcome => {
          if (success(kind, body, status)) return { kind: 'ok' };
          // The transport maps any throw here to NETWORK, so classify now and throw after it returns.
          const code = failure(body) ? business[`${status} ${body.error.code}`] : undefined;
          if (code) return { kind: 'business', code, status };
          return { kind: 'invalid', status };
        },
        signal
      );
      // A confirmed 500 may follow a partial effect on the server: stay conservative.
      if (outcome.kind === 'business')
        throw new PilotAuthError(
          outcome.code,
          messages[outcome.code],
          outcome.status,
          outcome.code === 'SERVER'
        );
      if (outcome.kind === 'invalid')
        throw new PilotAuthError(
          'INVALID_RESPONSE',
          messages.INVALID_RESPONSE,
          outcome.status,
          true
        );
    } catch (error) {
      if (error instanceof PilotAuthError) throw error;
      if (!(error instanceof ApiClientError))
        throw new PilotAuthError('INVALID_RESPONSE', messages.INVALID_RESPONSE, undefined, true);
      const { code } = error;
      if (code === 'CONFIG' || code === 'INVALID_REQUEST')
        throw new PilotAuthError(code, messages[code]);
      if (code === 'HTTP')
        // Not in the route's contract: a proxy, a redirect or another deployment answered.
        throw new PilotAuthError('INVALID_RESPONSE', messages.INVALID_RESPONSE, error.status, true);
      if (code === 'NETWORK' || code === 'TIMEOUT' || code === 'ABORTED')
        throw new PilotAuthError(code, messages[code], undefined, error.ambiguousWrite);
      // An oversized request is refused before dispatch; a malformed response leaves the effect unknown.
      if (code === 'BODY_LIMIT' && error.status === undefined)
        throw new PilotAuthError('INVALID_REQUEST', messages.INVALID_REQUEST);
      throw new PilotAuthError('INVALID_RESPONSE', messages.INVALID_RESPONSE, error.status, true);
    }
  }

  return {
    read(signal?: AbortSignal): Promise<LedgerSnapshot> {
      return request(
        { method: 'GET', path: API_PATHS.snapshot },
        (data, status) => {
          if (!isLedgerSnapshot(data))
            throw new ApiClientError(
              'INVALID_RESPONSE',
              'Dữ liệu sổ giao dịch không hợp lệ.',
              status
            );
          return data;
        },
        signal
      );
    },
    register: (credentials, signal) => mutate('register', credentials, signal),
    login: (credentials, signal) => mutate('login', credentials, signal),
    logout: signal => mutate('logout', undefined, signal),
  };
}
