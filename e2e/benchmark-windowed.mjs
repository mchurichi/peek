/**
 * Manual browser benchmark for log-list materialisation. Runs actual Peek CLI
 * binaries with isolated DBs, identical stdin fixtures, and Chromium CDP.
 * No assertions about timing, and no mocked HTTP/WS or raised query limits.
 *
 * node e2e/benchmark-windowed.mjs baseline-bin variant-bin [rows=1000] [pairs=3]
 * optional CHROMIUM_BIN for an installed Chromium; PEEK_BENCH_SCREEN_DIR for PNGs.
 * PEEK_BENCH_ORDER=AA1,AA2 or A,B / B,A runs a bounded pair only;
 * PEEK_BENCH_THIRD_BIN plus an order containing C compares another variant.
 * PEEK_BENCH_REP labels separately locked pairs for aggregation.
 */
import { chromium } from 'playwright';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp, writeFile, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { performance } from 'node:perf_hooks';
import { setTimeout as delay } from 'node:timers/promises';

const [base, variant, countStr = '1000', pairsStr = '3'] = process.argv.slice(2);
const count = Number(countStr), pairs = Number(pairsStr);
if (!base || !variant || !Number.isInteger(count) || count < 300 || !Number.isInteger(pairs) || pairs < 1) {
  throw new Error('usage: benchmark-windowed.mjs BASE VARIANT [ROWS>=300] [PAIRS>=1]');
}
const steps = [...new Set([100, 300, count])].filter(n => n <= count);
const records = Array.from({length: count}, (_, i) => {
  const n = i + 1;
  const log = {level: ['INFO', 'WARN', 'ERROR', 'DEBUG'][i % 4],
    msg: 'bench-' + n + ' ' + 'request completed '.repeat(1 + i % 8),
    time: new Date(Date.UTC(2026, 11, 29, 12) + n * 1000).toISOString(),
    service: ['api', 'auth', 'db'][i % 3], user_id: 'user-' + i % 111,
    request_id: 'req-' + n, latency: i % 357};
  if (i % 17 === 0) log.stack_trace = 'at Main.run\nat Worker.request\nat Transport.send';
  if (i % 37 === 0) log.msg += ' L' + 'a'.repeat(240);
  return JSON.stringify(log);
});
const port = Number(process.env.PEEK_BENCH_PORT || 19213);
const url = 'http://127.0.0.1:' + port;
const errors = [];
let browser;
const metricNames = ['TaskDuration', 'ScriptDuration', 'LayoutDuration', 'RecalcStyleDuration', 'JSHeapUsedSize', 'Nodes'];
const round = n => +n.toFixed(3);
function delta(after, before) {
  return Object.fromEntries(metricNames.filter(n => n.endsWith('Duration'))
    .map(n => [n + 'Ms', round((after[n] - before[n]) * 1000)]));
}
async function metrics(cdp) {
  const {metrics} = await cdp.send('Performance.getMetrics');
  return Object.fromEntries(metrics.filter(m => metricNames.includes(m.name)).map(m => [m.name, m.value]));
}
async function settle(page) {
  await page.evaluate(() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r))));
}
async function ready(page, n) {
  await page.waitForFunction(n => {
    const logical = Number(document.querySelector('.peek-records')?.textContent?.replace(/\D/g, ''));
    const tail = document.querySelector('.log-table-body')?.lastElementChild;
    const last = tail?.classList.contains('detail-row')
      ? tail.previousElementSibling?.querySelector('.col-msg-text')?.textContent : null;
    return logical === n && last?.startsWith('bench-' + n + ' ');
  }, n, {timeout: 60000});
  await settle(page);
}
async function cpuSample(browserSession) {
  const {processInfo} = await browserSession.send('SystemInfo.getProcessInfo');
  return new Map(processInfo.map(p => [p.id,p.cpuTime]));
}
function cpuDelta(after, before) {
  let ms=0, exited=0;
  for (const [id, seconds] of after) ms += (seconds-(before.get(id)||0))*1000;
  for (const id of before.keys()) if (!after.has(id)) exited++;
  return {browserCPUMs:round(ms), browserProcessesExited:exited};
}
async function browserPssMiB(browserSession) {
  // Linux-only proportional memory; avoid summing shared pages as RSS.
  if (process.platform !== 'linux') return null;
  try {
    const {processInfo} = await browserSession.send('SystemInfo.getProcessInfo');
    const values = await Promise.all(processInfo.map(async p => {
      const status=await readFile('/proc/'+p.id+'/smaps_rollup','utf8');
      const match=status.match(/^Pss:\s+(\d+)\s+kB/m);
      if (!match) throw new Error('Pss unavailable');
      return Number(match[1]);
    }));
    return round(values.reduce((sum,v)=>sum+v,0)/1024);
  } catch { return null; }
}
async function snapshot(page, cdp, browserSession) {
  await cdp.send('HeapProfiler.collectGarbage');
  const m = await metrics(cdp);
  return {...await page.evaluate(() => {
    const container = document.querySelector('.log-container');
    const rows = [...document.querySelectorAll('.log-row')];
    return {mountedRows: rows.length, elements: document.querySelectorAll('*').length,
      scrollHeight: container.scrollHeight, rowHeight: rows[0]?.querySelector('.col-time')?.getBoundingClientRect().height,
      atTail: container.scrollHeight - container.scrollTop - container.clientHeight < 5};
  }), heapMiB: round(m.JSHeapUsedSize / 1048576), cdpNodes: m.Nodes,
    browserPssMiB: await browserPssMiB(browserSession)};
}

async function run(label, binary, rep) {
  const dir = await mkdtemp(join(tmpdir(), 'peek-window-bench-'));
  const config = join(dir, 'empty.toml');
  await writeFile(config, '');
  const child = spawn(resolve(binary), ['--port', String(port), '--config', config, '--no-browser',
    '--db-path', join(dir, 'db'), '--all', '--retention-days', '0', '--retention-size', '10GB'],
    {stdio:['pipe','ignore','pipe']});
  let stderr = '';
  child.stderr.on('data', d => { stderr = (stderr + d).slice(-6000); });
  const context = await browser.newContext({viewport: {width: 1400, height: 900}});
  const page = await context.newPage();
  page.on('pageerror', e => errors.push(String(e)));
  const cdp = await context.newCDPSession(page);
  await cdp.send('Performance.enable');
  const browserSession = await browser.newBrowserCDPSession();
  try {
    for (let i=0; ; i++) {
      try { if ((await fetch(url + '/health')).ok) break; } catch {}
      if (i >= 100 || child.exitCode !== null) throw new Error('server not ready: ' + stderr);
      await delay(100);
    }
    await page.goto(url);
    await page.getByText('Connected', {exact:true}).waitFor();
    // Initial snapshot must finish before writing; nothing is seeded out-of-band.
    await delay(300);
    await cdp.send('HeapProfiler.collectGarbage');
    let last = 0, results = [];
    for (const mark of steps) {
      const startMetrics = await metrics(cdp);
      const cpuBefore = await cpuSample(browserSession);
      const started = performance.now();
      const loads = [];
      while (last < mark) {
        const next = Math.min(last + 25, mark);
        const t0 = performance.now();
        if (!child.stdin.write(records.slice(last, next).join('\n') + '\n')) await once(child.stdin, 'drain');
        await ready(page, next);
        loads.push(round(performance.now() - t0));
        last = next;
      }
      const elapsed = performance.now() - started;
      const after = await metrics(cdp);
      const cpuAfter = await cpuSample(browserSession);
      const sorted = [...loads].sort((a,b)=>a-b);
      results.push({records:mark, loadMs:round(elapsed), batchP50Ms:sorted[Math.floor(sorted.length/2)],
        batchP95Ms:sorted[Math.ceil(sorted.length*0.95)-1], ...delta(after,startMetrics), ...cpuDelta(cpuAfter,cpuBefore),
        ...await snapshot(page,cdp,browserSession)});
    }
    // Compare exact same scroll offsets relative to logical list height.
    // Time until the target log is visible, not just a fixed number of frames.
    await page.locator('.auto-scroll-checkbox').uncheck();
    const previous = await metrics(cdp);
    const scrolls = await page.evaluate(async () => {
      const c = document.querySelector('.log-container'), values = [];
      const rowHeight = document.querySelector('.log-row > .col-time').getBoundingClientRect().height;
      for (const fraction of [0,.25,.75,.5,1,.15,.95,0]) {
        const desired = Math.round((c.scrollHeight - c.clientHeight) * fraction);
        const t = performance.now();
        c.scrollTop = desired;
        const expected = Math.floor(desired / rowHeight) + 1;
        const rect = c.getBoundingClientRect();
        const top = rect.top + document.querySelector('.log-table-header').offsetHeight;
        let first = null, visible = 0, frames = 0;
        do {
          await new Promise(r => requestAnimationFrame(r));
          frames++;
          const seen = new Map();
          for (let y=top+5; y<rect.bottom-2; y+=18) {
            const row = document.elementFromPoint(rect.left+50,y)?.closest('.log-row');
            if (row) seen.set(row.dataset.id,row.querySelector('.col-msg-text').textContent);
          }
          visible = seen.size;
          first = Number([...seen.values()][0]?.match(/bench-(\d+)/)?.[1] || 0) || null;
          if (first !== null && Math.abs(expected - first) <= 1 && visible > 0) break;
        } while (frames < 120 && performance.now() - t < 5000);
        values.push({fraction,ms:performance.now()-t,visible,first,expected,frames,
          correct:first !== null && Math.abs(expected - first) <= 1 && visible > 0});
      }
      return values;
    });
    if (scrolls.some(s => !s.correct)) throw new Error('jump did not display target row: ' + JSON.stringify(scrolls));
    const scrollMetrics = delta(await metrics(cdp), previous);
    // Headless Chromium does not expose its browser Find UI. Test the
    // native document-search substrate with a uniquely identifiable offscreen
    // record instead; a viewport-only variant may omit it.
    const documentSearch = await page.evaluate(async () => {
      const c = document.querySelector('.log-container');
      c.scrollTop = c.scrollHeight;
      await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
      return {offscreen: ![...document.querySelectorAll('.log-row .col-msg-text')]
        .some(el => el.textContent.startsWith('bench-1 ') &&
          el.getBoundingClientRect().bottom >= c.getBoundingClientRect().top)};
    });
    await cdp.send('DOM.enable');
    const {searchId,resultCount}=await cdp.send('DOM.performSearch',{query:'bench-1 request completed'});
    await cdp.send('DOM.discardSearchResults',{searchId});
    documentSearch.matches = resultCount;
    if (process.env.PEEK_BENCH_SCREEN_DIR && rep === 0) {
      await page.screenshot({path: join(process.env.PEEK_BENCH_SCREEN_DIR, label + '.png')});
    }
    const stats = await (await fetch(url + '/stats')).json();
    if (stats.total_logs !== count) throw new Error('server count mismatch: '+JSON.stringify(stats));
    if (errors.length) throw new Error('page errors: '+errors.join('; '));
    return {label,rep,results,scrolls,scrollMetrics,documentSearch};
  } finally {
    await browserSession.detach();
    await context.close();
    const ended = once(child,'exit');
    child.kill('SIGTERM');
    await Promise.race([ended,delay(3000)]);
    if (child.exitCode === null && child.signalCode === null) {child.kill('SIGKILL');await ended;}
    await rm(dir,{recursive:true,force:true});
  }
}
try {
  browser = await chromium.launch({headless:true,
    ...(process.env.CHROMIUM_BIN ? { executablePath: process.env.CHROMIUM_BIN } : {}),
    args:['--disable-gpu','--no-sandbox']});
  console.log(JSON.stringify({type:'environment', browser:browser.version(), count, pairs}));
  // Same-binary two-run A/A first; subsequent paired interleaving reverses order.
  // A caller sharing a runner can release its measurement lock between pairs.
  const selected = process.env.PEEK_BENCH_ORDER?.split(',');
  const binaries = {AA1:base,AA2:base,A:base,B:variant};
  if (process.env.PEEK_BENCH_THIRD_BIN) binaries.C=process.env.PEEK_BENCH_THIRD_BIN;
  if (selected && (!selected.length || selected.some(x=>!Object.hasOwn(binaries,x)))) {
    throw new Error('PEEK_BENCH_ORDER accepts AA1,AA2,A,B, and C if PEEK_BENCH_THIRD_BIN is supplied');
  }
  const orders = selected ? [[Number(process.env.PEEK_BENCH_REP || '0'), selected.map(x=>[x,binaries[x]])]]
    : [[-1,[['AA1',base],['AA2',base]]],
      ...Array.from({length:pairs},(_,i)=>[i,i%2===0 ? [['A',base],['B',variant]] : [['B',variant],['A',base]]])];
  for (const [rep, order] of orders) {
    for (const [label, binary] of order) {
      console.log(JSON.stringify(await run(label,binary,rep)));
    }
  }
} finally { await browser?.close(); }
