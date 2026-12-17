import test from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { createApiClient, ApiClientError } from '../.test-build/api/client.js';
import { isLedgerCommand, isLedgerSnapshot, isCommandResult, isApiError } from '../.test-build/api/validation.js';
import { createMockLedgerStore } from '../.test-build/mocks/ledger-store.js';
const snapshot=()=>createMockLedgerStore(()=>Date.parse('2026-12-04T05:00:00Z')).read();
test('DUC-22 Zod schema: strict DTOs, unsafe map keys and no coercion',()=>{
  assert.equal(isLedgerSnapshot(snapshot()),true);
  for(const mutate of [
    s=>s.extra=true,s=>s.accounts[0].extra=true,s=>s.transactions[0].amount='1000',
    s=>s.revision=Number.MAX_SAFE_INTEGER+1,s=>s.businessDay='2026-02-30',
    s=>s.balances=JSON.parse('{"__proto__":1}'),s=>s.balances.constructor=1,
    s=>s.totals.income=-1,s=>s.accounts[0].icon='constructor',
    s=>s.transactions[0].amount=0,s=>s.rules[0].generated=[{date:'bad',transactionId:'qa'}],
  ]){const value=snapshot();mutate(value);assert.equal(isLedgerSnapshot(value),false);}
  assert.equal(isLedgerCommand({type:'recurring.sync'}),true);
  assert.equal(isLedgerCommand(JSON.parse('{"type":"recurring.sync","__proto__":{}}')),false);
  assert.equal(isLedgerCommand(Object.create({type:'recurring.sync'})),false);
  assert.equal(isLedgerCommand({type:'adjustment.save',id:'qa',account:'cash-1',delta:0,note:''}),false);
  assert.equal(isApiError({code:'CONFLICT',message:' ',fieldErrors:{}}),false);
  assert.equal(isCommandResult({ok:true,data:snapshot(),error:{}}),false);
  assert.equal(isCommandResult({ok:false,error:{code:'NOT_FOUND',message:'Missing'}}),true);
});
test('DUC-22 Axios: actual redirect is never followed, including POST',async()=>{
  let targets=0,commands=0,reads=0;
  const server=createServer((req,res)=>{
    if(req.url==='/target'){targets++;res.writeHead(200,{'content-type':'application/json'});res.end(JSON.stringify(snapshot()));return;}
    if(req.method==='POST')commands++;else reads++;
    res.writeHead(307,{location:'/target'});res.end();
  });
  server.listen(0,'127.0.0.1');await once(server,'listening');
  try{
    const api=createApiClient({origin:'http://127.0.0.1:'+server.address().port});
    await assert.rejects(api.read(),e=>e instanceof ApiClientError&&!e.ambiguousWrite);
    await assert.rejects(api.execute({type:'recurring.sync'}),e=>e instanceof ApiClientError&&e.ambiguousWrite);
    assert.equal(targets,0);assert.equal(commands,1);assert.equal(reads,1);
  }finally{await new Promise(resolve=>server.close(resolve));}
});
