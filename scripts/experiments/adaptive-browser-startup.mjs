// Actual CLI and Chromium startup during single-file catch-up. Optional lab regression, not a timing threshold.
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { createRequire } from 'node:module';
import { mkdtemp, writeFile, appendFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { createServer } from 'node:net';
const require = createRequire(import.meta.url);
const { chromium } = require('playwright');
const stop = ms => new Promise(r => setTimeout(r, ms));
async function freePort() {
  const server = createServer(); server.listen(0, '127.0.0.1'); await once(server, 'listening');
  const port = server.address().port; await new Promise(r => server.close(r)); return port;
}
async function until(fn, timeout = 30000) {
  const end = performance.now() + timeout;
  do { try { if (await fn()) return; } catch {} await stop(20); } while (performance.now() < end);
  throw new Error('condition timed out');
}
async function run(binary) {
  const dir = await mkdtemp(join(process.env.PEEK_TEST_ROOT || tmpdir(), 'adaptive-browser-'));
  const path = join(dir, 'app.log');
  const rows = Array.from({length: 1500}, (_,i) => JSON.stringify({msg:`startup-${i} ${'x'.repeat(1200+i%30)}`, request_id:`startup-${i}`}));
  const payload = rows.join('\n')+'\n'; await writeFile(path,payload);
  const port = await freePort(); const url = 'http://127.0.0.1:' + port;
  const browser = await chromium.launch({headless:true, executablePath:process.env.PEEK_CHROMIUM || undefined,args:['--no-sandbox']});
  const page=await browser.newPage({viewport:{width:1200,height:800}});
  let sockets=0, closed=0, snapshots=0, live=0, errors=[];
  page.on('pageerror',e=>errors.push(e.message)); page.on('websocket', ws=>{
    if (!ws.url().endsWith('/logs')) return;
    sockets++; ws.on('close',()=>closed++);
    ws.on('framereceived', frame=>{try{const msg=JSON.parse(frame.payload);if(msg.type==='results')snapshots++;if(msg.type==='log')live++;}catch{}});
  });
  const proc=spawn(binary,['--config',join(dir,'absent.toml'),'--db-path',join(dir,'db'),'--port',String(port),'--no-browser','--all','--retention-days','0','--retention-size','0KB','--follow',path,'--from-start'],{stdio:['ignore','ignore','pipe'],env:{...process.env,GOMAXPROCS:'2'}});
  let logs='';proc.stderr.on('data',c=>logs+=c);
  const postQuery=async query=>await (await fetch(url+'/query',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({query,limit:2000})})).json();
  try {
    await until(async()=> (await fetch(url+'/')).ok);
    const observedBeforeNavigation=await (await fetch(url+'/sources')).json();
    await page.goto(url,{waitUntil:'domcontentloaded'});
    await page.locator('.search-editor-input').waitFor({timeout:30000});
    await until(()=>snapshots>0);
    await until(async()=>{const state=(await (await fetch(url+'/sources')).json()).sources[0];return state?.lag===0 && state.generations[0].offset===Buffer.byteLength(payload);});
    const q=await postQuery('*'); if(q.total!==1500 || new Set(q.logs.map(r=>r.raw)).size!==1500 || rows.some(r=> !q.logs.some(x=>x.raw===r)))throw new Error('startup storage oracle differs');
    const sentinel='{"msg":"post-startup sentinel","request_id":"post-startup"}\n';
    await appendFile(path,sentinel);
    await page.locator('.log-row').filter({hasText:'post-startup sentinel'}).first().waitFor({timeout:30000});
    const checked=await postQuery('request_id:"post-startup"');if(checked.total!==1)throw new Error('wrong sentinel query');
    if(errors.length)throw new Error(errors.join('; '));
    return {binary,records:q.total+1,prior_offset:observedBeforeNavigation.sources[0]?.generations[0]?.offset??null,sockets,closed,snapshots,live,rendered_rows:await page.locator('.log-row').count(),sentinel_visible:true};
  } catch(e){throw new Error(`${e.message}\n${logs.slice(-2000)}`)} finally {
    await browser.close();if(proc.exitCode===null && proc.signalCode===null){proc.kill('SIGTERM');await once(proc,'exit');}await rm(dir,{recursive:true,force:true});
  }
}
const [base,variant,pairs='3']=process.argv.slice(2);
if(!base||!variant)throw new Error('Usage: node adaptive-browser-startup.mjs BASE_PEEK VARIANT_PEEK [pairs]');
for(let i=0;i<Number(pairs);i++){
  const arms=[['base',resolve(base)],['variant',resolve(variant)]];if(i%2)arms.reverse();
  for(const [arm,bin] of arms)console.log(JSON.stringify({arm,pair:i+1,...await run(bin)}));
}
