import { createApiClient } from '@/api/client';
import { createHttpLedgerSession } from '@/api/ledger-session';
import type { LedgerRuntime } from './ledger-runtime';

export async function disablePreviousMockWorker(){
  if(!('serviceWorker' in navigator))return;
  const script=new URL('/mockServiceWorker.js',location.origin).href;
  const registrations=await navigator.serviceWorker.getRegistrations();
  for(const registration of registrations){
    if([registration.active,registration.waiting,registration.installing].some(w=>w?.scriptURL===script))await registration.unregister();
  }
  // A previously controlled document may remain controlled until reload.
  if(navigator.serviceWorker.controller?.scriptURL===script)throw Error('Tải lại trang để thoát chế độ dữ liệu mẫu.');
}
export async function bootstrapLedger():Promise<LedgerRuntime>{
  let stop:(()=>void)|undefined;
  const mock=import.meta.env.MODE==='prototype';
  try{
    if(import.meta.env.MODE==='prototype'){
      const {startMockWorker}=await import('@/mocks/browser');
      stop=await startMockWorker();
    }else{
      await disablePreviousMockWorker();
    }
    const origin=mock?location.origin:import.meta.env.VITE_API_ORIGIN;
    if(!origin)throw Error('Chưa cấu hình địa chỉ API.');
    const api=createApiClient({origin});
    let initial=await api.read();
    // Prototype only. Real recurring processing is backend-owned, never client-scheduled.
    if(mock){
      const result=await api.execute({type:'recurring.sync'});
      if(!result.ok)throw Error(result.error.message);
      initial=result.data;
    }
    return {session:createHttpLedgerSession(api,initial,{refreshRecurring:mock}),mock};
  }catch(error){stop?.();throw error;}
}
