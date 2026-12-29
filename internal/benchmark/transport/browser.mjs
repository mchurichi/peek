// Optional Chromium end-to-end transport benchmark, using actual Peek UI.
// node internal/benchmark/transport/browser.mjs BASE VARIANT
import { chromium } from 'playwright';
import { spawn } from 'node:child_process';
import { mkdtemp, writeFile, rm } from 'node:fs/promises';
import { once } from 'node:events';
import { dirname, join, resolve } from 'node:path';
import { createServer } from 'node:net';
import { setTimeout as sleep } from 'node:timers/promises';
import assert from 'node:assert/strict';
const [base,variant] = process.argv.slice(2).map(p=>resolve(p));
const cp = process.env.PEEK_EXP_CHROMIUM;
const launch = cp ? {executablePath:cp,args:['--disable-gpu']} : {};
const perPhase=60, rate=35;
const qs=(data,q)=>[...data].sort((a,b)=>a-b)[Math.ceil(data.length*q)-1];
async function port() {
  const s=createServer(); await new Promise((res,rej)=>s.once('error',rej).listen(0,'127.0.0.1',res));
  const p=s.address().port; await new Promise(res=>s.close(res)); return p;
}
async function poll(f,timeout=10000) {
  const end=Date.now()+timeout;
  while(Date.now()<end){if(await f())return;await sleep(15);}
  throw new Error('condition timed out');
}
async function run(binary,mode) {
  const dir=await mkdtemp(join(process.env.PEEK_EXP_DB_ROOT||dirname(base),'peek-browser099-'));
  const config=join(dir,'config.toml'); await writeFile(config,'');
  const p=await port();const url='http://127.0.0.1:'+p;
  const proc=spawn(binary,['--port',String(p),'--all','--no-browser','--config',config,'--db-path',join(dir,'db'),'--retention-days','0'],{stdio:['pipe','ignore','pipe'],env:{...process.env,GOMAXPROCS:'2'}});
  const exit=once(proc,'exit');let error='';proc.stderr.on('data',b=>{error+=b});
  let browser;
  try {
    await poll(async()=>{try{return (await fetch(url+'/health')).ok}catch{return false}});
    browser=await chromium.launch({headless:true,...launch});
    const page=await browser.newPage({viewport:{width:1400,height:900}});
    const cdp=await page.context().newCDPSession(page);
    await cdp.send('Performance.enable');
    let snapshots=0;
    page.on('websocket',ws=>ws.on('framereceived',({payload})=>{try{if(JSON.parse(payload).type==='results') snapshots++}catch{}}));
    page.on('response',r=>{if(r.url().endsWith('/logs/sse')&&r.ok())snapshots++});
    await page.addInitScript(()=>{
      window.transportLatencies=Object.create(null);
      const observe=new MutationObserver(changes=>{
        const now=Date.now();
        for(const change of changes)for(const node of change.addedNodes){
          if(node.nodeType!==1)continue;
          const cells=node.matches('.col-msg-text')?[node]:node.querySelectorAll('.col-msg-text');
          for(const cell of cells){
            const m=cell.textContent.match(/^exp099_(\d+)_(\d+) /);
            if(m && !(m[1] in window.transportLatencies)) window.transportLatencies[m[1]]=now-Number(m[2]);
          }
        }
      });
      observe.observe(document,{subtree:true,childList:true});
    });
    const started=Date.now();
    await page.goto(url+(mode==='sse'?'/?transport=sse':'/'));
    await page.locator('.ws-status', {hasText:'Connected'}).waitFor();
    await poll(()=>snapshots>=1);
    const setup_ms=Date.now()-started;
    const initial=Object.fromEntries((await cdp.send('Performance.getMetrics')).metrics.map(x=>[x.name,x.value]));
    let elapsed_ms=0,control_ms=null,lastPainted;
    for(let ph=0;ph<2;ph++){
      if(ph){
        const begin=Date.now(), count=snapshots;
        const input=page.locator('.search-editor-input');
        await input.fill('level:ERROR');await input.press('Enter');
        await poll(()=>snapshots>count);
        await poll(async()=>await page.locator('.log-row').count()===perPhase/2);
        control_ms=Date.now()-begin;
      }
      const t0=Date.now();
      for(let i=ph*perPhase;i<(ph+1)*perPhase;i++){
        await sleep(Math.max(0,t0+(i-ph*perPhase)*1000/rate-Date.now()));
        const line={timestamp:'2026-12-29T00:00:00Z',level:i%2?'INFO':'ERROR',msg:`exp099_${i}_${Date.now()} `+'x'.repeat(16+(i%8)*32),seq:i,service:'api'};
        if(!proc.stdin.write(JSON.stringify(line)+'\n'))await once(proc.stdin,'drain');
      }
      const expected=ph?perPhase:perPhase;
      await poll(async()=>await page.locator('.log-row').count()===expected);
      elapsed_ms+=Date.now()-t0;
      lastPainted=await page.evaluate(()=>Object.keys(window.transportLatencies).length);
    }
    const lat=await page.evaluate(()=>window.transportLatencies);
    // First phase delivered all, second only ERROR. Every expected unique
    // seq must have appeared, while filtered second-phase INFO never did.
    for(let i=0;i<2*perPhase;i++){
      assert.equal(i in lat,i<perPhase||i%2===0,'unexpected DOM appearance '+i);
    }
    assert.equal(lastPainted,perPhase+perPhase/2);
    const final=Object.fromEntries((await cdp.send('Performance.getMetrics')).metrics.map(x=>[x.name,x.value]));
    const lats=Object.values(lat);
    return {mode,setup_ms,control_ms,elapsed_ms,delivered:lats.length,p50_ms:qs(lats,.5),p95_ms:qs(lats,.95),
      js_heap_mib:final.JSHeapUsedSize/(1024**2),nodes:final.Nodes,renderer_task_s:final.TaskDuration-initial.TaskDuration,
      script_s:final.ScriptDuration-initial.ScriptDuration};
  } catch(e) {
    throw new Error(String(e)+'\nPeek stderr: '+error.slice(-1000),{cause:e});
  } finally {
    if(browser)await browser.close();
    if(proc.exitCode===null)proc.kill('SIGTERM');
    await exit;
    await rm(dir,{force:true,recursive:true});
  }
}
for(let pair=0;pair<4;pair++){
  const arms=pair===0?[['A',base,'ws'],['A2',base,'ws']]:[['A',base,'ws'],['B',variant,'sse']];
  if(pair%2)arms.reverse();
  for(const [arm,binary,mode] of arms)console.log(JSON.stringify({...await run(binary,mode),pair,arm,kind:pair===0?'AA':'AB'}));
}
