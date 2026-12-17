import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { setupServer } from 'msw/node';
import { makeHandlers } from '../../.stack-spike-build/tests/msw-spike/handlers.js';
import { createMockLedgerStore } from '../../.stack-spike-build/src/mocks/ledger-store.js';
import { runStackChecks } from '../../.stack-spike-build/tests/stack-spike/checks.js';
let hits=0;
const upstream=createServer((_req,res)=>{hits++;res.writeHead(503);res.end();});
upstream.listen(0,'127.0.0.1');await once(upstream,'listening');
const origin='http://127.0.0.1:'+upstream.address().port;
const store=createMockLedgerStore(()=>Date.parse('2026-12-04T05:00:00Z'));
const server=setupServer(...makeHandlers(origin,store));
try{
  server.listen({onUnhandledRequest:'error'});
  assert.equal(await runStackChecks(origin),'Stack checks passed');
  assert.equal(hits,0,'no leakage to underlying server');
  console.log('Node stack checks passed');
}finally{server.close();await new Promise(resolve=>upstream.close(resolve));}
