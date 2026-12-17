import type { Locale } from '@/shared/i18n/locale';
import en from './locales/en.json';
import vi from './locales/vi.json';

export const pilotCopy = { vi, en } satisfies Record<Locale, typeof vi>;

// Stable codes owned by the pilot runtime (src/api/pilot-auth.ts). Anything else
// falls back to UNKNOWN; server-provided text is never rendered.
const messageCodes = {
  success: ['REGISTERED'],
  info: ['SESSION_EXPIRED'],
  error: {
    AUTH_UNCONFIRMED: 'AUTH_UNCONFIRMED',
    REGISTER_UNCONFIRMED: 'REGISTER_UNCONFIRMED',
    INVALID_CREDENTIALS: 'INVALID_CREDENTIALS',
    USERNAME_TAKEN: 'USERNAME_TAKEN',
    VALIDATION_FAILED: 'VALIDATION_FAILED',
    INVALID_BODY: 'VALIDATION_FAILED',
    INVALID_REQUEST: 'VALIDATION_FAILED',
    RATE_LIMITED: 'RATE_LIMITED',
    BUSY: 'BUSY',
    UNAVAILABLE: 'UNAVAILABLE',
    NETWORK: 'UNAVAILABLE',
    TIMEOUT: 'UNAVAILABLE',
    ABORTED: 'UNAVAILABLE',
    SERVER: 'UNAVAILABLE',
    INVALID_RESPONSE: 'UNAVAILABLE',
    FORBIDDEN: 'UNAVAILABLE',
    NOT_FOUND: 'UNAVAILABLE',
    CONFIG: 'UNAVAILABLE',
  },
} as const;

export type PilotMessage = { kind: 'error' | 'success' | 'info'; text: string };

export function pilotMessage(locale: Locale, code: string | undefined): PilotMessage | null {
  const messages = pilotCopy[locale].messages;
  if (!code) return null;
  if ((messageCodes.success as readonly string[]).includes(code))
    return { kind: 'success', text: messages.REGISTERED };
  if ((messageCodes.info as readonly string[]).includes(code))
    return { kind: 'info', text: messages.SESSION_EXPIRED };
  const key =
    code in messageCodes.error
      ? messageCodes.error[code as keyof typeof messageCodes.error]
      : 'UNKNOWN';
  return { kind: 'error', text: messages[key] };
}

export const fillPilotMessage = (text: string, values: Record<string, string | number>) =>
  text.replace(/\{([A-Za-z_][A-Za-z0-9_]*)\}/g, (token, name: string) =>
    String(values[name] ?? token)
  );
