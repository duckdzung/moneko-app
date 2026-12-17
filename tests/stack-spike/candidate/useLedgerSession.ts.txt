import { useMemo } from 'react';
import { useStore } from 'zustand';
import { useLedgerRuntime } from './ledger-runtime';
import { presentLedger } from './ledger-presentation';

export function useLedgerSession(){
  const {session,mock}=useLedgerRuntime();
  const state=useStore(session.store);
  const presentation=useMemo(()=>presentLedger(state.snapshot),[state.snapshot]);
  return {...state,...presentation,execute:session.execute,syncRecurring:session.syncRecurring,
    reconcile:session.reconcile,resumeAfterReview:session.resumeAfterReview,isBusy:session.isBusy,mock};
}
