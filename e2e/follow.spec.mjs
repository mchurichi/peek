import { test, expect } from '@playwright/test';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp, appendFile, writeFile, rename, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { executeSearch, portForTestFile } from './helpers.mjs';

test('live files, source filters, graceful shutdown and offline rotation', async ({ page, request }, info) => {
  const dir = await mkdtemp(join(tmpdir(), 'peek-follow-'));
  const port = portForTestFile(info);
  const url = 'http://127.0.0.1:' + port;
  const bin = join(dir, 'peek');
  const app = join(dir, 'app.log');
  const worker = join(dir, 'worker.log');
  let proc;

  async function start() {
    proc = spawn(bin, ['--port', String(port), '--no-browser', '--db-path', join(dir, 'db'),
      '--config', join(dir, 'empty.toml'), '--follow', app, '--follow', worker],
      { stdio: ['ignore', 'ignore', 'inherit'] });
    await expect.poll(async () => {
      try {
        const res = await request.get(url + '/sources');
        const data = await res.json();
        return data.sources.filter(s => s.state === 'following').length;
      } catch { return 0; }
    }).toBe(2);
  }

  async function stop() {
    if (!proc || proc.exitCode !== null || proc.signalCode) return;
    const exited = once(proc, 'exit');
    proc.kill('SIGTERM');
    expect(await exited).toEqual([0, null]);
  }

  try {
    execFileSync('go', ['build', '-o', bin, './cmd/peek']);
    await writeFile(app, 'old history\n');
    await writeFile(worker, '');
    await start();
    await page.goto(url);
    await expect(page.locator('.search-editor-input')).toBeVisible();
    await appendFile(app, '{"msg":"live app","source":"original"}\n');
    await appendFile(worker, 'live worker\n');
    const rows = page.locator('.log-row');
    await expect(rows).toHaveCount(2);
    await executeSearch(page, '@source.name:"app.log"');
    await expect(rows).toHaveCount(1);
    await expect(rows.first()).toContainText('live app');
    await rows.first().locator('.col-chevron').click();
    await expect(page.locator('.field-key').filter({ hasText: '@source.name' })).toBeVisible();
    await expect(page.getByText('original', { exact: true })).toBeVisible();
    await page.goto('about:blank');
    await stop();
    await rename(app, app + '.3');
    await writeFile(app + '.1', 'recovered archive\n');
    await writeFile(app, 'current generation\n');
    await start();
    await page.goto(url);
    await expect(rows).toHaveCount(4);
    await expect(page.getByText('recovered archive', {exact: true})).toBeVisible();
    const status = await (await request.get(url + '/sources')).json();
    expect(status.sources.find(s => s.path === app).gaps[0].reason).toContain('.2');
  } finally {
    await stop();
    await rm(dir, { recursive: true, force: true });
  }
});
