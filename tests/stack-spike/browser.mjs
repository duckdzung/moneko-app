import { chromium } from '../e2e/node_modules/playwright/index.mjs';
import { spawn } from 'node:child_process';
import { setTimeout as delay } from 'node:timers/promises';
import assert from 'node:assert/strict';
const origin='http://127.0.0.1:4177';
const server=spawn('yarn',['vite','preview','tests/stack-spike','--host','127.0.0.1','--port','4177','--strictPort'],{stdio:'inherit'});
let browser;
try{
  let ready=false;
  for(let i=0;i<50;i++){try{ready=(await fetch(origin)).ok;if(ready)break;}catch{}await delay(200);}
  assert.ok(ready,'Fixture server not ready');
  browser=await chromium.launch();
  const context=await browser.newContext({serviceWorkers:'allow'});
  await context.route('**/*',route=>new URL(route.request().url()).origin===origin?route.continue():route.abort());
  const page=await context.newPage();
  page.on('pageerror',error=>console.error(error));
  await page.goto(origin);
  await page.getByRole('heading',{name:'Stack checks passed',exact:true}).waitFor({timeout:20000});
  console.log('Chromium stack checks passed');
  await context.close();
}finally{await browser?.close();server.kill();}
