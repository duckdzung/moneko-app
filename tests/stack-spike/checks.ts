import { createApiClient, ApiClientError } from '../../src/api/client.js';
import { createHttpLedgerSession } from '../../src/api/ledger-session.js';
import type { LedgerCommand } from '../../src/api/contracts.js';
import { isLedgerCommand } from '../../src/api/validation.js';

function check(condition: unknown, label: string): asserts condition {
  if (!condition) throw Error('DUC-22 stack spike: '+label);
}
export async function runStackChecks(origin:string){
  const command:LedgerCommand={type:'transaction.save',id:'spike-stack-write',draft:{kind:'expense',amount:1000,account:'cash-1',target:'',category:'e011',date:'2026-12-04',fee:0,feeCategory:'',note:'Synthetic'}};
  check(isLedgerCommand(command),'Zod accepts typed command');
  for(const invalid of [{...command,extra:true},{...command,id:'constructor'},{...command,draft:{...command.draft,amount:'1000'}},{...command,draft:{...command.draft,amount:Number.MAX_SAFE_INTEGER+1}},{...command,draft:{...command.draft,date:'2026-02-30'}},{...command,draft:{...command.draft,serverOwned:true}}]){
    check(!isLedgerCommand(invalid),'Zod rejects invalid command');
  }
  let requests=0;
  const observedFetch:typeof fetch=async(input,init)=>{
    const request=new Request(input,init);
    check(request.credentials==='omit'&&request.redirect==='error'&&request.cache==='no-store','actual Fetch policy');
    check(!request.headers.has('authorization')&&!request.headers.has('x-xsrf-token'),'no ambient auth headers');
    requests++;
    // Constructing a Request can transfer ownership of its body. Forward the
    // constructed request, never reuse the original consumed POST request.
    return globalThis.fetch(request);
  };
  const fetchImpl=observedFetch;
  const api=createApiClient({origin,fetchImpl}),initial=await api.read();
  const session=createHttpLedgerSession(api,initial);
  const other=createHttpLedgerSession(api,initial);
  let notifications=0;const unsubscribe=session.subscribe(()=>notifications++);
  const result=await session.execute(command);
  check(result.ok,'Axios actual HTTP write: '+(!result.ok?result.error.code:'ok'));
  check(session.getState().snapshot.balances['cash-1']===initial.balances['cash-1']-1000,'Zustand confirmed snapshot');
  check(other.getState().snapshot===initial&&notifications>0,'isolated vanilla stores');
  const duplicate=await session.execute(command);
  check(!duplicate.ok&&duplicate.error.code==='CONFLICT','normalized conflict');
  const missing=await session.execute({type:'transaction.delete',id:'spike-stack-missing'});
  check(!missing.ok&&missing.error.code==='NOT_FOUND','normalized missing');
  const short=createApiClient({origin,fetchImpl,timeoutMs:150});
  const recovering=createHttpLedgerSession(short,await api.read());
  const delayed=await recovering.execute({...command,id:'spike-delayed-write'});
  check(!delayed.ok&&delayed.error.code==='RECONCILIATION_REQUIRED','timeout after dispatch blocks writes');
  const count=requests;
  check(!(await recovering.execute({...command,id:'spike-stack-blocked'})).ok&&requests===count,'no blind replay');
  const fresh=await api.read();
  check(fresh.transactions.filter(t=>t.id==='spike-delayed-write').length===1,'committed write discovered');
  check(await recovering.reconcile()&&recovering.resumeAfterReview(),'explicit reconciliation and review');
  const abort=new AbortController();abort.abort();
  try {await api.execute({...command,id:'spike-stack-aborted'},abort.signal);throw Error('expected abort');}
  catch(error){check(error instanceof ApiClientError&&error.code==='ABORTED'&&!error.ambiguousWrite,'pre-dispatch abort');}
  check(!(await api.read()).transactions.some(t=>t.id==='spike-stack-aborted'||t.id==='spike-stack-blocked'),'blocked writes not committed');
  const bounded=createApiClient({origin,fetchImpl,maxResponseBytes:16});
  try {await bounded.read();throw Error('expected body limit');}
  catch(error){check(error instanceof ApiClientError&&error.code==='BODY_LIMIT','bounded stream');}
  unsubscribe();
  return 'Stack checks passed';
}
