import { test, expect } from '@playwright/test';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp, appendFile, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { executeSearch, portForTestFile } from './helpers.mjs';

test('SSE UI preserves live filtering and reconnect snapshot', async ({page, request}, info) => {
  const dir = await mkdtemp(join(tmpdir(), 'peek-sse-'));
  const port = portForTestFile(info);
  const url = 'http://127.0.0.1:' + port;
  const bin = join(dir, 'peek');
  const app = join(dir, 'app.log');
  let proc;
  async function start() {
    proc = spawn(bin,['--port',String(port),'--no-browser','--db-path',join(dir,'db'),
      '--config',join(dir,'empty.toml'),'--follow',app],{stdio:['ignore','ignore','inherit']});
    await expect.poll(async () => {
      try {
        const data = await (await request.get(url+'/sources')).json();
        return data.sources[0]?.state;
      } catch {return null;}
    }).toBe('following');
  }
  async function stop() {
    if (!proc || proc.exitCode!==null || proc.signalCode) return;
    const exited = once(proc,'exit');
    proc.kill('SIGTERM');
    expect(await exited).toEqual([0,null]);
  }
  try {
    execFileSync('go',['build','-o',bin,'./cmd/peek']);
    await writeFile(app,'');
    await start();
    const initial = page.waitForResponse(r=>r.url().endsWith('/logs/sse') && r.ok());
    await page.goto(url+'/?transport=sse');
    await initial;
    const rows = page.locator('.log-row');
    await appendFile(app,'{"level":"INFO","msg":"keep before"}\n{"level":"ERROR","msg":"problem before"}\n');
    await expect(rows).toHaveCount(2);
    const changed = page.waitForResponse(r=>r.url().endsWith('/logs/sse') && r.ok());
    await executeSearch(page,'level:ERROR');
    await changed;
    await expect(rows).toHaveCount(1);
    await appendFile(app,'{"level":"INFO","msg":"must hide"}\n{"level":"ERROR","msg":"problem live"}\n');
    await expect(rows).toHaveCount(2);
    await expect(page.getByText('problem live',{exact:true})).toBeVisible();
    await expect(page.getByText('must hide',{exact:true})).toHaveCount(0);
    // Leave page open across full server restart; offline record recovered by
    // follower and fresh results after reconnect, with same selected filter.
    await stop();
    await appendFile(app,'{"level":"ERROR","msg":"problem offline"}\n');
    await start();
    await expect(rows).toHaveCount(3);
    await expect(page.getByText('problem offline',{exact:true})).toBeVisible();
    await expect(page.getByText('must hide',{exact:true})).toHaveCount(0);
    await page.goto('about:blank');
  } finally {
    await stop();
    await rm(dir,{recursive:true,force:true});
  }
});
