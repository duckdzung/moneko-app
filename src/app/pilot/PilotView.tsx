import { useEffect, useId, useRef, useState } from 'react';
import type { FormEvent, ReactNode } from 'react';
import { Wallet, ArrowDownLeft, ArrowUpRight, LogOut } from 'lucide-react';
import type { LedgerSnapshot } from '@/api/contracts';
import { NekoMascot, Logo } from '@/shared/brand/Brand';
import { accountCopy } from '@/components/accounts/account-copy';
import { englishMoney, money, prettyDate } from '@/shared/business/money';
import type { Locale } from '@/shared/i18n/locale';
import { Button, Input } from '@/shared/ui/Controls';
import { productSurfaceClass } from '@/styles/product-surface';
import { fillPilotMessage, pilotCopy, pilotMessage } from './pilot-copy';
import styles from './Pilot.module.css';

export type PilotCredentials = { username: string; password: string };
export type PilotAuthMode = 'register' | 'login';

export type PilotState =
  | { kind: 'loading' }
  | { kind: 'anonymous'; busy?: boolean; messageCode?: string; suggestedMode?: PilotAuthMode }
  | { kind: 'ready'; snapshot: LedgerSnapshot }
  | { kind: 'unavailable' }
  | { kind: 'logout-unconfirmed' };

export type PilotViewProps = {
  locale: Locale;
  state: PilotState;
  onCredentials: (mode: PilotAuthMode, credentials: PilotCredentials) => void;
  onLogout: () => void;
  onRetry: () => void;
  /** Optional: renders a language switch when the host can change the app locale. */
  onLocaleChange?: (locale: Locale) => void;
};

const RECENT_LIMIT = 8;

export function PilotView({
  locale,
  state,
  onCredentials,
  onLogout,
  onRetry,
  onLocaleChange,
}: PilotViewProps) {
  return (
    <div className={productSurfaceClass}>
      <main lang={locale} className={styles.page}>
        <Backdrop />
        {state.kind === 'loading' && <LoadingView locale={locale} />}
        {state.kind === 'anonymous' && (
          <AnonymousView
            key={state.messageCode === 'REGISTERED' ? 'registered' : 'credentials'}
            locale={locale}
            state={state}
            onCredentials={onCredentials}
            onLocaleChange={onLocaleChange}
          />
        )}
        {state.kind === 'ready' && (
          <LedgerView
            locale={locale}
            snapshot={state.snapshot}
            onLogout={onLogout}
            onLocaleChange={onLocaleChange}
          />
        )}
        {state.kind === 'unavailable' && (
          <UnavailableView locale={locale} onRetry={onRetry} onLocaleChange={onLocaleChange} />
        )}
        {state.kind === 'logout-unconfirmed' && (
          <LogoutUnconfirmedView
            locale={locale}
            onRetry={onRetry}
            onLocaleChange={onLocaleChange}
          />
        )}
      </main>
    </div>
  );
}

function Backdrop() {
  return (
    <div aria-hidden="true" className={styles.backdrop}>
      <div className={styles.grain} />
    </div>
  );
}

function Brand({
  locale,
  onLocaleChange,
  children,
}: {
  locale: Locale;
  onLocaleChange?: PilotViewProps['onLocaleChange'];
  children?: ReactNode;
}) {
  return (
    <div className={styles.brand}>
      <Logo />
      <p className={styles.tagline} lang="en">
        Money made simple.
      </p>
      {children}
      {onLocaleChange && (
        <Button
          className={styles.language}
          lang={locale === 'vi' ? 'en' : 'vi'}
          onClick={() => onLocaleChange(locale === 'vi' ? 'en' : 'vi')}
        >
          {pilotCopy[locale].common.language}
        </Button>
      )}
    </div>
  );
}

function LoadingView({ locale }: { locale: Locale }) {
  const copy = pilotCopy[locale];
  return (
    <section className={styles.center}>
      <Brand locale={locale} />
      <div
        className={`${styles.statusCard} animate-in fade-in slide-in-from-bottom-2 duration-200 motion-reduce:animate-none`}
      >
        <NekoMascot className={styles.neko} />
        <h1 className={styles.h2}>{copy.loading.title}</h1>
        <p className={styles.muted}>{copy.loading.description}</p>
      </div>
    </section>
  );
}

function UnavailableView({
  locale,
  onRetry,
  onLocaleChange,
}: {
  locale: Locale;
  onRetry: () => void;
  onLocaleChange?: PilotViewProps['onLocaleChange'];
}) {
  const copy = pilotCopy[locale];
  return (
    <section className={styles.center}>
      <Brand locale={locale} onLocaleChange={onLocaleChange} />
      <div
        className={`${styles.statusCard} animate-in fade-in slide-in-from-bottom-2 duration-200 motion-reduce:animate-none`}
      >
        <NekoMascot mood="curious" className={styles.neko} />
        <h1 className={styles.h2}>{copy.unavailable.title}</h1>
        <p role="alert" className={styles.muted}>
          {copy.unavailable.description}
        </p>
        <Button variant="primary" autoFocus onClick={onRetry}>
          {copy.unavailable.retry}
        </Button>
      </div>
    </section>
  );
}

function LogoutUnconfirmedView({
  locale,
  onRetry,
  onLocaleChange,
}: {
  locale: Locale;
  onRetry: () => void;
  onLocaleChange?: PilotViewProps['onLocaleChange'];
}) {
  const copy = pilotCopy[locale];
  return (
    <section className={styles.center}>
      <Brand locale={locale} onLocaleChange={onLocaleChange} />
      <div
        className={`${styles.statusCard} animate-in fade-in slide-in-from-bottom-2 duration-200 motion-reduce:animate-none`}
      >
        <NekoMascot mood="curious" className={styles.neko} />
        <h1 className={styles.h2}>{copy.logoutUnconfirmed.title}</h1>
        <p role="alert" tabIndex={-1} autoFocus className={styles.warning}>
          {copy.logoutUnconfirmed.description}
        </p>
        <Button variant="primary" onClick={onRetry}>
          {copy.logoutUnconfirmed.retry}
        </Button>
      </div>
    </section>
  );
}

function AnonymousView({
  locale,
  state,
  onCredentials,
  onLocaleChange,
}: {
  locale: Locale;
  state: Extract<PilotState, { kind: 'anonymous' }>;
  onCredentials: PilotViewProps['onCredentials'];
  onLocaleChange?: PilotViewProps['onLocaleChange'];
}) {
  const busy = state.busy ?? false;
  const message = pilotMessage(locale, state.messageCode);
  // Registration only creates the account, so a fresh one always lands on sign-in.
  const suggestedMode: PilotAuthMode | undefined =
    state.suggestedMode ?? (state.messageCode === 'REGISTERED' ? 'login' : undefined);
  const messageRef = useRef<HTMLParagraphElement>(null);
  // A message belongs to the attempt that produced it; switching mode retires it.
  const [retired, setRetired] = useState<string | undefined>(undefined);
  // Each finished attempt is a new message, even when the runtime repeats the same code.
  const [finishedAttempts, setFinishedAttempts] = useState(0);
  const [wasBusy, setWasBusy] = useState(busy);
  if (wasBusy && !busy) {
    setWasBusy(busy);
    setRetired(undefined);
    setFinishedAttempts(count => count + 1);
  } else if (wasBusy !== busy) {
    setWasBusy(busy);
  }
  const visible = message && retired !== state.messageCode ? message : null;
  const messageKey = visible ? `${state.messageCode}:${finishedAttempts}` : null;

  useEffect(() => {
    if (!messageKey) return;
    messageRef.current?.focus();
  }, [messageKey]);

  return (
    <section className={styles.auth}>
      <div className={styles.authIntro}>
        <Brand locale={locale} onLocaleChange={onLocaleChange}>
          <span className={styles.badge}>{pilotCopy[locale].pilot.badge}</span>
        </Brand>
        <div className={styles.authArt}>
          <NekoMascot className={styles.authNeko} />
          <p className={styles.authHeadline}>{pilotCopy[locale].ledger.title}</p>
          <p className={styles.authSub}>{pilotCopy[locale].auth.note}</p>
        </div>
      </div>
      <div
        className={`${styles.authCard} animate-in fade-in slide-in-from-bottom-2 duration-200 motion-reduce:animate-none`}
      >
        <CredentialsForm
          key={state.messageCode === 'REGISTERED' ? 'registered' : 'credentials'}
          locale={locale}
          initialMode={suggestedMode ?? 'login'}
          busy={busy}
          message={visible}
          messageRef={messageRef}
          onSwitch={() => setRetired(state.messageCode)}
          onCredentials={onCredentials}
        />
      </div>
    </section>
  );
}

function CredentialsForm({
  locale,
  initialMode,
  busy,
  message,
  messageRef,
  onSwitch,
  onCredentials,
}: {
  locale: Locale;
  initialMode: PilotAuthMode;
  busy: boolean;
  message: ReturnType<typeof pilotMessage>;
  messageRef: React.RefObject<HTMLParagraphElement | null>;
  onSwitch: () => void;
  onCredentials: PilotViewProps['onCredentials'];
}) {
  const copy = pilotCopy[locale];
  const [mode, setMode] = useState<PilotAuthMode>(initialMode);
  // Credentials live only in memory for the current attempt.
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [missing, setMissing] = useState<'username' | 'password' | null>(null);
  const id = useId();
  const usernameRef = useRef<HTMLInputElement>(null);
  const passwordRef = useRef<HTMLInputElement>(null);
  const registering = mode === 'register';
  const heading = registering ? copy.auth.register : copy.auth.login;

  const selectMode = (next: PilotAuthMode) => {
    if (next === mode || busy) return;
    setMode(next);
    setMissing(null);
    setPassword('');
    onSwitch();
  };

  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const gap = !username.trim() ? 'username' : !password ? 'password' : null;
    if (gap) {
      setMissing(gap);
      (gap === 'username' ? usernameRef : passwordRef).current?.focus();
      return;
    }
    onCredentials(mode, { username: username.trim(), password });
    // Drop the typed password right away; it is never kept beyond the attempt.
    setPassword('');
  };

  const fieldError = (field: 'username' | 'password') => (
    <p id={`${id}-${field}-error`} className={styles.fieldError}>
      {copy.auth[field === 'username' ? 'requiredUsername' : 'requiredPassword']}
    </p>
  );

  return (
    <form className={styles.form} method="post" aria-busy={busy} onSubmit={submit} noValidate>
      <div role="group" aria-label={copy.auth.modeLabel} className={styles.modes}>
        <button
          type="button"
          className={styles.mode}
          aria-pressed={!registering}
          disabled={busy}
          onClick={() => selectMode('login')}
        >
          {copy.auth.toLogin}
        </button>
        <button
          type="button"
          className={styles.mode}
          aria-pressed={registering}
          disabled={busy}
          onClick={() => selectMode('register')}
        >
          {copy.auth.toRegister}
        </button>
      </div>
      <h1 className={styles.h1}>{heading.title}</h1>
      <p className={styles.muted}>{heading.description}</p>
      {message && (
        <p
          ref={messageRef}
          tabIndex={-1}
          role={message.kind === 'error' ? 'alert' : 'status'}
          className={message.kind === 'error' ? styles.errorNotice : styles.successNotice}
        >
          {message.text}
        </p>
      )}
      <label className={styles.label} htmlFor={`${id}-username`}>
        {copy.auth.username}
      </label>
      <Input
        ref={usernameRef}
        id={`${id}-username`}
        name="username"
        autoComplete="username"
        autoCapitalize="none"
        spellCheck={false}
        value={username}
        onChange={event => {
          setUsername(event.target.value);
          if (missing === 'username') setMissing(null);
        }}
        disabled={busy}
        autoFocus={!message}
        aria-invalid={missing === 'username' || undefined}
        aria-describedby={missing === 'username' ? `${id}-username-error` : undefined}
      />
      {missing === 'username' && fieldError('username')}
      <label className={styles.label} htmlFor={`${id}-password`}>
        {copy.auth.password}
      </label>
      <Input
        ref={passwordRef}
        id={`${id}-password`}
        name="password"
        type="password"
        autoComplete={registering ? 'new-password' : 'current-password'}
        value={password}
        onChange={event => {
          setPassword(event.target.value);
          if (missing === 'password') setMissing(null);
        }}
        disabled={busy}
        aria-invalid={missing === 'password' || undefined}
        aria-describedby={missing === 'password' ? `${id}-password-error` : undefined}
      />
      {missing === 'password' && fieldError('password')}
      <Button type="submit" variant="primary" loading={busy} className={styles.submit}>
        {busy ? copy.common.busy : registering ? copy.auth.submitRegister : copy.auth.submitLogin}
      </Button>
      <p className={styles.hint}>{copy.auth.note}</p>
    </form>
  );
}

function LedgerView({
  locale,
  snapshot,
  onLogout,
  onLocaleChange,
}: {
  locale: Locale;
  snapshot: LedgerSnapshot;
  onLogout: () => void;
  onLocaleChange?: PilotViewProps['onLocaleChange'];
}) {
  const copy = pilotCopy[locale].ledger;
  const formatAmount = locale === 'en' ? englishMoney : money;
  const accounts = snapshot.accounts.filter(account => !account.archived);
  const recent = [...snapshot.transactions]
    .sort((a, b) => b.date.localeCompare(a.date) || a.id.localeCompare(b.id))
    .slice(0, RECENT_LIMIT);
  const empty = accounts.length === 0 && snapshot.transactions.length === 0;
  const total = accounts.reduce((sum, account) => sum + (snapshot.balances[account.id] ?? 0), 0);

  return (
    <div className={styles.ledger}>
      <header className={styles.ledgerHeader}>
        <Brand locale={locale} onLocaleChange={onLocaleChange}>
          <span className={styles.badge}>{pilotCopy[locale].pilot.badge}</span>
        </Brand>
        <button type="button" className={styles.logout} onClick={onLogout}>
          <LogOut size={18} aria-hidden="true" />
          {pilotCopy[locale].common.logout}
        </button>
      </header>
      {empty ? (
        <section
          className={`${styles.empty} animate-in fade-in slide-in-from-bottom-2 duration-200 motion-reduce:animate-none`}
        >
          <NekoMascot className={styles.neko} />
          <h1 className={styles.h1}>{copy.emptyTitle}</h1>
          <p className={styles.muted}>{copy.emptyDescription}</p>
          <p className={styles.hint}>
            {fillPilotMessage(copy.businessDay, { date: prettyDate(snapshot.businessDay) })}
          </p>
        </section>
      ) : (
        <>
          <section
            className={`${styles.summary} animate-in fade-in slide-in-from-bottom-2 duration-200 motion-reduce:animate-none`}
          >
            <div className={styles.balance}>
              <div className={styles.eyebrow}>
                <Wallet size={20} aria-hidden="true" />
                <span>{copy.totalBalance}</span>
              </div>
              <strong>{Number.isSafeInteger(total) ? formatAmount(total) : '—'}</strong>
              <span>
                {fillPilotMessage(copy.accountSummary[accounts.length === 1 ? 'one' : 'other'], {
                  count: accounts.length,
                })}
              </span>
            </div>
            <div className={styles.metric}>
              <div className={styles.eyebrow}>
                <span className={styles.iconIncome}>
                  <ArrowDownLeft size={20} aria-hidden="true" />
                </span>
                <span>{copy.income}</span>
              </div>
              <strong>{formatAmount(snapshot.totals.income)}</strong>
            </div>
            <div className={styles.metric}>
              <div className={styles.eyebrow}>
                <span className={styles.iconExpense}>
                  <ArrowUpRight size={20} aria-hidden="true" />
                </span>
                <span>{copy.expense}</span>
              </div>
              <strong>{formatAmount(snapshot.totals.expense)}</strong>
            </div>
          </section>
          <div
            className={`${styles.columns} animate-in fade-in slide-in-from-bottom-2 duration-200 delay-75 motion-reduce:animate-none`}
          >
            <section className={styles.card} aria-labelledby="pilot-accounts">
              <h2 id="pilot-accounts" className={styles.h2}>
                {copy.accounts}
              </h2>
              <ul className={styles.rows}>
                {accounts.length === 0 && <li className={styles.muted}>{copy.noAccounts}</li>}
                {snapshot.accounts.map(account => {
                  const value = snapshot.balances[account.id] ?? 0;
                  return (
                    <li key={account.id} className={styles.row}>
                      <div className={styles.rowCopy}>
                        <b>{account.label}</b>
                        <small>
                          {accountCopy[locale].types[account.type]}
                          {account.archived ? ' · ' + copy.archived : ''}
                        </small>
                      </div>
                      <b>{(value < 0 ? '−' : '') + formatAmount(Math.abs(value))}</b>
                    </li>
                  );
                })}
              </ul>
            </section>
            <section className={styles.card} aria-labelledby="pilot-recent">
              <h2 id="pilot-recent" className={styles.h2}>
                {copy.recent}
              </h2>
              <p className={styles.hint}>
                {fillPilotMessage(copy.recentHint, { count: recent.length })}
              </p>
              <ul className={styles.rows}>
                {recent.length === 0 && <li className={styles.muted}>{copy.noTransactions}</li>}
                {recent.map(transaction => {
                  const sign =
                    transaction.kind === 'expense' ? '−' : transaction.kind === 'income' ? '+' : '';
                  const tone =
                    transaction.kind === 'expense'
                      ? styles.expense
                      : transaction.kind === 'income'
                        ? styles.income
                        : undefined;
                  const kind =
                    transaction.kind === 'transfer' || transaction.kind === 'adjustment'
                      ? copy[transaction.kind]
                      : undefined;
                  return (
                    <li key={transaction.id} className={styles.row}>
                      <div className={styles.rowCopy}>
                        <b>{transaction.name}</b>
                        <small>
                          {prettyDate(transaction.date)}
                          {kind ? ' · ' + kind : ''}
                        </small>
                      </div>
                      <b className={tone}>
                        {sign}
                        {formatAmount(Math.abs(transaction.amount))}
                      </b>
                    </li>
                  );
                })}
              </ul>
            </section>
          </div>
        </>
      )}
      <footer className={styles.footer}>
        {fillPilotMessage(copy.businessDay, { date: prettyDate(snapshot.businessDay) })}
      </footer>
    </div>
  );
}
