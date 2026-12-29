// Linux real Chromium/CLI synthetic browser response baseline; no real data.
import { createRequire } from 'node:module'
import { spawn, execFileSync } from 'node:child_process'
import { once } from 'node:events'
import { readFile, readdir, writeFile, appendFile, mkdtemp, rm } from 'node:fs/promises'
import { statSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { createServer } from 'node:net'
import { performance } from 'node:perf_hooks'
import assert from 'node:assert/strict'
const require = createRequire(import.meta.url)
const { chromium } = require('playwright')
const sleep=ms=>new Promise(r=>setTimeout(r,ms))
const p95=xs=>[...xs].sort((a,b)=>a-b)[Math.ceil(xs.length*.95)-1]
const base=resolve(process.argv[2]), variant=resolve(process.argv[3]), root=resolve(process.argv[4])
const aa=Number(process.argv[5]??3), ab=Number(process.argv[6]??3)
const executablePath=process.env.PEEK_CHROMIUM
const hz=Number(execFileSync('getconf',['CLK_TCK'],{encoding:'utf8'}))
const pagesize=Number(execFileSync('getconf',['PAGESIZE'],{encoding:'utf8'}))

async function port() {
  const s=createServer()
  await new Promise(r=>s.listen(0,'127.0.0.1',r))
  const p=s.address().port
  await new Promise(r=>s.close(r))
  return p
}
async function get(p,path,body) {
  const r=await fetch('http://127.0.0.1:'+p+path,body?{
    method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)}:{})
  if(!r.ok) throw Error(r.status)
  return r.json()
}
async function waitOffset(p,proc,offset) {
  const deadline=performance.now()+45000
  while(performance.now()<deadline) {
    if(proc.exitCode!==null) throw Error('Peek exited')
    try {
      const v=(await get(p,'/sources')).sources
      if(v.length===1 && v[0].generations.length===1 && v[0].generations[0].offset===offset) return v[0]
    } catch {}
    await sleep(15)
  }
  throw Error('offset timeout')
}
async function stop(proc) {
  if(proc&&proc.exitCode===null) {
    proc.kill('SIGTERM')
    await Promise.race([once(proc,'exit'),sleep(20000)])
    if(proc.exitCode===null) {proc.kill('SIGKILL'); await once(proc,'exit');throw Error('shutdown timed out')}
    assert.equal(proc.exitCode,0)
  }
}
async function treeMetrics(rootPid) {
  // Sum RSS (shared pages can be counted multiple times). CPU ticks include
  // still-live descendants; the renderer/browser remain alive until sampling.
  const stats=[]
  for (const name of await readdir('/proc')) {
    if(!/^\d+$/.test(name)) continue
    try {
      const s=await readFile('/proc/'+name+'/stat','utf8')
      const a=s.slice(s.lastIndexOf(')')+2).trim().split(/\s+/)
      stats.push({pid:Number(name),ppid:Number(a[1]),ticks:Number(a[11])+Number(a[12]),rss:Number(a[21])*pagesize})
    } catch {}
  }
  const ids=new Set([rootPid])
  for(let i=0;i<stats.length;i++) {
    const n=ids.size
    for(const s of stats) if(ids.has(s.ppid))ids.add(s.pid)
    if(ids.size===n)break
  }
  const selected=stats.filter(s=>ids.has(s.pid))
  return {ticks:selected.reduce((n,s)=>n+s.ticks,0),rss:selected.reduce((n,s)=>n+s.rss,0)}
}
async function run(bin) {
  const dir=await mkdtemp(join(root,'peek-retention-browser-'))
  const file=join(dir,'events.log'),db=join(dir,'db'),cfg=join(dir,'config.toml')
  const rows=Array.from({length:360},(_,i)=>JSON.stringify({
    time:new Date(Date.UTC(2026,11,29,12)+i).toISOString(),
    msg:'ui-'+String(i+1).padStart(4,'0'),level:'INFO',
    request_id:'req-'+i,service:i%2?'auth':'api',payload:'synthetic'
  }))
  const pre=rows.slice(0,300).join('\n')+'\n'
  await writeFile(file,pre)
  await writeFile(cfg,'[storage]\nretention_days=0\nretention_size="0MB"\n')
  let proc, browser, browserServer, sampler
  let samplePending
  const spawnPeek=async()=> {
    const p=await port()
    proc=spawn(bin,['--db-path',db,'--config',cfg,'--port',String(p),'--no-browser','--all','--follow',file,'--from-start'],
      {stdio:['ignore','ignore','inherit'],env:{...process.env,GOMAXPROCS:'2'}})
    return p
  }
  try {
    let p=await spawnPeek()
    const initial=await waitOffset(p,proc,Buffer.byteLength(pre))
    await stop(proc)
    browserServer=await chromium.launchServer({headless:true,executablePath,args:['--disable-gpu','--no-sandbox','--disable-dev-shm-usage']})
    browser=await chromium.connect(browserServer.wsEndpoint(),{timeout:30000})
    const page=await browser.newPage({viewport:{width:1280,height:800}})
    const errors=[];page.on('pageerror',e=>errors.push(String(e)))
    const cpuStart=await treeMetrics(browserServer.process().pid)
    let peak=cpuStart.rss
    sampler=setInterval(()=>{
      if(!samplePending) samplePending=treeMetrics(browserServer.process().pid)
       .then(m=>{peak=Math.max(peak,m.rss)}).finally(()=>{samplePending=null})
    },250)
    const start=performance.now()
    p=await spawnPeek()
    const resumed=await waitOffset(p,proc,Buffer.byteLength(pre))
    const serverStartupMs=performance.now()-start
    assert.equal(resumed.generations[0].id,initial.generations[0].id)
    const url='http://127.0.0.1:'+p
    const nav=performance.now()
    await page.goto(url)
    await page.waitForFunction(()=>{
      const c=document.querySelector('.log-container');if(!c)return false
      const box=c.getBoundingClientRect()
      return [...c.querySelectorAll('.log-row .col-msg-text')].some(r=>{
        const b=r.getBoundingClientRect();return b.height>0&&b.bottom>box.top&&b.top<box.bottom
      })
    })
    const firstRowMs=performance.now()-nav
    await page.locator('.peek-records').filter({hasText:'100 records'}).waitFor()
    await page.locator('.log-row').last().waitFor({state:'attached'})
    const completeMs=performance.now()-nav
    assert.equal(await page.locator('.log-row').count(),100)
    await page.getByText('Connected',{exact:true}).waitFor()
    await page.locator('.auto-scroll-checkbox').check()
    const lives=[]
    for(let i=300;i<360;i+=10) {
      const batch=rows.slice(i,i+10).join('\n')+'\n'
      const t=performance.now()
      await appendFile(file,batch)
      await page.locator('.log-row').filter({hasText:'ui-'+String(i+10).padStart(4,'0')}).waitFor({state:'attached'})
      await page.locator('.peek-records').filter({hasText:(i-200+10)+' records'}).waitFor()
      lives.push(performance.now()-t)
    }
    assert.equal(await page.locator('.log-row').count(),160)
    await page.locator('.auto-scroll-checkbox').uncheck()
    const jumps=[]
    for(const fraction of [0,.8,.2,1,.5,0]) {
      const result=await page.evaluate(f=>new Promise(resolve=>{
        const c=document.querySelector('.log-container')
        const start=performance.now()
        c.scrollTop=f*(c.scrollHeight-c.clientHeight)
        requestAnimationFrame(()=>requestAnimationFrame(()=>{
          const top=c.getBoundingClientRect().top
          const bottom=c.getBoundingClientRect().bottom
          const row=[...c.querySelectorAll('.log-row')].find(r=>{
            const b=r.querySelector('.col-msg-text').getBoundingClientRect()
            return b.top>=top+20&&b.bottom<=bottom
          })
          resolve({ms:performance.now()-start,visible:row?.querySelector('.col-msg-text').textContent})
        }))
      }),fraction)
      assert.match(result.visible??'',/ui-/);jumps.push(result.ms)
    }
    await page.locator('.log-row').first().locator('.col-chevron').click()
    assert.match(await page.locator('.log-row').first().getAttribute('class'),/expanded/)
    await page.locator('.log-row').first().locator('.col-chevron').click()
    const q=await get(p,'/query',{query:'request_id:"req-359"',limit:2})
    assert.equal(q.total,1); assert.equal(q.logs[0].raw,rows[359])
    await page.locator('.search-editor-input').fill('request_id:"req-359"')
    await page.locator('.search-editor-input').press('Enter')
    await page.locator('.peek-records').filter({hasText:'1 records'}).waitFor()
    assert.match(await page.locator('.log-row').first().innerText(),/ui-0360/)
    assert.deepEqual(errors,[])
    const final=await treeMetrics(browserServer.process().pid)
    clearInterval(sampler);await samplePending
    peak=Math.max(peak,final.rss)
    const server=await treeMetrics(proc.pid)
    const serverStatus=await readFile('/proc/'+proc.pid+'/status','utf8')
    const serverPeak=Number(serverStatus.match(/^VmHWM:\s+(\d+)/m)?.[1]??0)*1024
    await stop(proc)
    return {server_startup_ms:serverStartupMs,navigation_first_row_ms:firstRowMs,
      startup_first_row_ms:serverStartupMs+firstRowMs,full_render_ms:completeMs,
      live_p95_ms:p95(lives),jump_p95_ms:p95(jumps),browser_cpu_ticks:final.ticks-cpuStart.ticks,
      browser_cpu_s:(final.ticks-cpuStart.ticks)/hz,browser_peak_rss_bytes:peak,
      server_cpu_s:server.ticks/hz,server_peak_rss_bytes:serverPeak,records:360,oracle:true}
  } finally {
    if(sampler)clearInterval(sampler)
    await samplePending
    if(proc&&proc.exitCode===null){proc.kill('SIGKILL');await once(proc,'exit')}
    if(browser)await browser.close()
    if(browserServer)await browserServer.close()
    await rm(dir,{recursive:true,force:true})
  }
}
console.log(JSON.stringify({binaries_bytes:[statSync(base).size,statSync(variant).size],
  browser:'Headless Chromium',rows:360,clock_ticks_per_second:hz,page_size_bytes:pagesize,aa,ab}))
for(let i=0;i<Math.max(aa,ab);i++) {
  for(const [group,count,right] of [['AA',aa,base],['AB',ab,variant]]) {
    if(i>=count)continue
    const order=[['left',base],['right',right]]
    if((i+(group==='AB'?1:0))%2)order.reverse()
    for(const [arm,bin] of order)console.log(JSON.stringify({group,pair:i+1,arm,...await run(bin)}))
  }
}
