import { StrictMode } from 'react';
import { MotionGlobalConfig } from 'framer-motion';

// Check if we should skip animations based on URL parameters
const urlParams = new URLSearchParams(window.location.search);
const shouldSkipAnimations = urlParams.get('shouldSkipAnimations') === 'true';
const mode = urlParams.get('mode');
const isEditableMode = mode === 'editable';

// Disable animations for editable mode or when explicitly requested
if (shouldSkipAnimations || isEditableMode) {
  MotionGlobalConfig.skipAnimations = true;
}

// The approved product is light-only; no competing dark theme or render mutation.
document.documentElement.classList.remove('dark');
const addBrokenImageHandler = () => {
  document.addEventListener('error', function (e) {
    if (e.target instanceof HTMLImageElement) {
      const img = e.target;
      if (!img.dataset.fallbackApplied) {
        img.dataset.fallbackApplied = 'true';

        // Create a simple fallback SVG icon as data URL
        const fallbackSvg = `data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='24' height='24' viewBox='0 0 24 24' fill='none' stroke='%239ca3af' stroke-width='2' stroke-linecap='round' stroke-linejoin='round'%3E%3Crect width='18' height='18' x='3' y='3' rx='2' ry='2'/%3E%3Ccircle cx='9' cy='9' r='2'/%3E%3Cpath d='m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21'/%3E%3C/svg%3E`;
        img.src = fallbackSvg;
        img.classList.add('broken-image-fallback');
        if (!img.alt || img.alt.trim() === '') {
          img.alt = 'Image not available';
        }
      }
    }
  }, true);
};

addBrokenImageHandler();
import { createRoot } from 'react-dom/client';
import './index.css';
import { productSurfaceClass } from './styles/product-surface';
import App from './App.tsx';
import { bootstrapLedger } from './app/bootstrap-ledger';
import { LedgerRuntimeContext } from './app/ledger-runtime';
import { resolveStartupCopy } from './app/startup/startup-copy';
import { readLocalePreference } from './shared/i18n/locale-preference';
import { Button } from './shared/ui/Controls';

const startupLocale = readLocalePreference();
document.documentElement.lang = startupLocale;
const startupCopy = resolveStartupCopy(startupLocale);
const root = createRoot(document.getElementById('root')!);

function boot() {
  root.render(
    <main className={productSurfaceClass} lang={startupLocale}>
      <p role="status">{startupCopy.loading}</p>
    </main>,
  );
  void bootstrapLedger()
    .then(runtime => root.render(
      <StrictMode>
        <LedgerRuntimeContext.Provider value={runtime}>
          <App initialLocale={startupLocale} />
        </LedgerRuntimeContext.Provider>
      </StrictMode>,
    ))
    .catch(() => root.render(
      <main className={productSurfaceClass} lang={startupLocale}>
        <h1>{startupCopy.failureTitle}</h1>
        <p role="alert">{startupCopy.failureDescription}</p>
        <Button onClick={boot}>{startupCopy.retry}</Button>
      </main>,
    ));
}

if (import.meta.env.MODE === 'authenticated-pilot') {
  void import('./app/authenticated-pilot-runtime')
    .then(({ mountAuthenticatedPilot }) => mountAuthenticatedPilot(root, startupLocale))
    .catch(() => root.render(
      <main className={productSurfaceClass} lang={startupLocale}>
        <h1>{startupCopy.failureTitle}</h1>
        <p role="alert">{startupCopy.failureDescription}</p>
      </main>,
    ));
} else {
  boot();
}
