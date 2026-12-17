import { setupWorker } from 'msw/browser';
import { createMockLedgerStore } from '../../src/mocks/ledger-store.js';
import { makeHandlers } from '../msw-spike/handlers.js';
import { runStackChecks } from './checks.js';
const status=document.getElementById('status')!;
async function boot(){
  const store=createMockLedgerStore(()=>Date.parse('2026-12-04T05:00:00Z'));
  const worker=setupWorker(...makeHandlers(location.origin,store));
  await worker.start({onUnhandledRequest:'error',serviceWorker:{url:'/mockServiceWorker.js'}});
  try{status.textContent=await runStackChecks(location.origin);}
  finally{worker.stop();}
}
void boot().catch(error=>{status.textContent='Failed: '+String(error);throw error;});
