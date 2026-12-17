import type { ComponentProps } from 'react';
import { flushSync } from 'react-dom';
import type { Root } from 'react-dom/client';
import { ApiClientError } from '@/api/client';
import { createPilotAuthClient, PilotAuthError } from '@/api/pilot-auth';
import type { Locale } from '@/shared/i18n/locale';
import { writeLocalePreference } from '@/shared/i18n/locale-preference';
import { disablePreviousMockWorker } from './bootstrap-ledger';
import { PilotView } from './pilot/PilotView';

type ViewState = ComponentProps<typeof PilotView>['state'];
type Credentials = { username: string; password: string };

export async function mountAuthenticatedPilot(root: Root, initialLocale: Locale): Promise<void> {
  // An already-controlled mock document must reload before it sends credentials.
  await disablePreviousMockWorker();
  const client = createPilotAuthClient();
  let state: ViewState = { kind: 'loading' };
  let activeRead: AbortController | undefined;
  let mutationPending = false;
  let logoutUnconfirmed = false;
  let needsProbe = false;
  let pageSuspended = false;
  let sessionWasConfirmed = false;
  let locale = initialLocale;

  function visible() {
    return !pageSuspended && document.visibilityState === 'visible';
  }

  function render(next: ViewState) {
    state = next;
    root.render(
      <PilotView
        locale={locale}
        state={next}
        onCredentials={(mode, credentials) => { void submit({ mode, credentials }); }}
        onLogout={() => { void logout(); }}
        onRetry={() => { void (logoutUnconfirmed ? logout() : probe()); }}
        onLocaleChange={nextLocale => {
          locale = nextLocale;
          document.documentElement.lang = nextLocale;
          writeLocalePreference(nextLocale);
          render(state);
        }}
      />,
    );
  }

  function cancelRead() {
    activeRead?.abort();
    activeRead = undefined;
  }

  async function probe() {
    if (!visible() || mutationPending || activeRead || logoutUnconfirmed) return;
    needsProbe = false;
    const request = new AbortController();
    activeRead = request;
    render({ kind: 'loading' });
    try {
      const snapshot = await client.read(request.signal);
      if (activeRead === request && visible()) {
        sessionWasConfirmed = true;
        render({ kind: 'ready', snapshot });
      }
    } catch (error) {
      if (activeRead !== request || !visible()) return;
      if (error instanceof ApiClientError && error.status === 401) {
        const expired = sessionWasConfirmed;
        sessionWasConfirmed = false;
        render({ kind: 'anonymous', ...(expired ? { messageCode: 'SESSION_EXPIRED' } : {}) });
      } else {
        render({ kind: 'unavailable' });
      }
    } finally {
      if (activeRead === request) activeRead = undefined;
    }
  }

  async function submit({ mode, credentials }: { mode: 'register' | 'login'; credentials: Credentials }) {
    if (state.kind !== 'anonymous' || mutationPending || !visible()) return;
    mutationPending = true;
    render({ kind: 'anonymous', busy: true });
    try {
      if (mode === 'register') {
        await client.register(credentials);
        render({ kind: 'anonymous', messageCode: 'REGISTERED' });
      } else {
        await client.login(credentials);
        needsProbe = true;
        render({ kind: 'loading' });
      }
    } catch (error) {
      if (error instanceof PilotAuthError && !error.uncertain) {
        render({ kind: 'anonymous', messageCode: error.code });
      } else {
        // Do not replay a request that might already have changed the session.
        render({
          kind: 'anonymous',
          messageCode: mode === 'register' ? 'REGISTER_UNCONFIRMED' : 'AUTH_UNCONFIRMED',
        });
      }
    } finally {
      mutationPending = false;
      if (needsProbe) void probe();
    }
  }

  async function logout() {
    if (mutationPending || (state.kind !== 'ready' && !logoutUnconfirmed)) return;
    mutationPending = true;
    cancelRead();
    render({ kind: 'loading' });
    try {
      await client.logout();
      logoutUnconfirmed = false;
      sessionWasConfirmed = false;
      render({ kind: 'anonymous' });
    } catch {
      logoutUnconfirmed = true;
      render({ kind: 'logout-unconfirmed' });
    } finally {
      mutationPending = false;
    }
  }

  function suspend() {
    // New reads start from scratch on return; a cached page must not restore the ledger.
    if (state.kind !== 'ready' && !activeRead) return;
    needsProbe = true;
    cancelRead();
    flushSync(() => render({ kind: 'loading' }));
  }

  document.addEventListener('visibilitychange', () => {
    if (!visible()) suspend();
    else if (needsProbe) void probe();
  });
  window.addEventListener('pagehide', () => {
    pageSuspended = true;
    suspend();
  });
  window.addEventListener('pageshow', () => {
    pageSuspended = false;
    if (needsProbe) void probe();
  });

  render({ kind: 'loading' });
  needsProbe = true;
  void probe();
}
