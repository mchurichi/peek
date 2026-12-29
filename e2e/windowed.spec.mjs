import { test, expect } from '@playwright/test';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { executeSearch, getScroll, portForTestFile, setScroll } from './helpers.mjs';

test('long live sessions keep all logical rows accessible while windowing the DOM', async ({page, request}, info) => {
  const dir = await mkdtemp(join(tmpdir(), 'peek-window-e2e-'));
  const port = portForTestFile(info), url = 'http://127.0.0.1:' + port;
  const bin = join(dir, 'peek'), config = join(dir, 'empty.toml');
  let proc;
  const n = 360;
  const lines = Array.from({length:n+10}, (_, i) => JSON.stringify({
    msg: 'win-' + String(i+1).padStart(4,'0'), level: ['INFO','WARN','ERROR'][i%3],
    time: new Date(Date.UTC(2026, 11, 29, 12) + i*1000).toISOString(),
    service: i%2 ? 'auth' : 'api', request_id: 'req-'+i,
    stack_trace: i%11 ? '' : 'at ExampleOne\nat ExampleTwo\nat ExampleThree',
  }));
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));

  async function send(from, to) {
    if (!proc.stdin.write(lines.slice(from,to).join('\n')+'\n')) await once(proc.stdin,'drain');
    await expect(page.locator('.peek-records')).toHaveText(to+' records');
    await expect(page.locator('.log-row').last()).toContainText('win-'+String(to).padStart(4,'0'));
  }

  async function visibleMessage() {
    return page.evaluate(() => {
      const container = document.querySelector('.log-container');
      const top = container.getBoundingClientRect().top + document.querySelector('.log-table-header').offsetHeight;
      const bottom = container.getBoundingClientRect().bottom;
      return [...container.querySelectorAll('.log-row')].find(row => {
        const box = row.querySelector('.col-msg-text').getBoundingClientRect();
        return box.top >= top + 20 && box.bottom <= bottom - 20;
      })?.querySelector('.col-msg-text').textContent;
    });
  }

  try {
    execFileSync('go',['build','-o',bin,'./cmd/peek']);
    await writeFile(config,'');
    proc = spawn(bin,['--port',String(port),'--config',config,'--no-browser','--db-path',join(dir,'db'),
      '--all','--retention-days','0','--retention-size','10GB'], {stdio:['pipe','ignore','inherit']});
    await expect.poll(async () => {
      try { return (await request.get(url+'/health')).ok(); } catch { return false; }
    }).toBe(true);
    await page.goto(url);
    await page.getByText('Connected',{exact:true}).waitFor();
    await expect(page.locator('.empty-state')).toBeVisible();
    for (let i=0; i<n; i+=20) await send(i,Math.min(i+20,n));

    const rows = page.locator('.log-row');
    await expect.poll(() => rows.count()).toBeLessThan(110);
    await expect(page.locator('.log-window-spacer')).toHaveCount(1);
    await expect.poll(() => page.evaluate(() => {
      const c=document.querySelector('.log-container');return c.scrollHeight-c.scrollTop-c.clientHeight;
    })).toBeLessThan(5);

    await page.locator('.auto-scroll-checkbox').uncheck();
    await setScroll(page,0);
    await expect(rows.first()).toContainText('win-0001');
    const height = await page.evaluate(() => document.querySelector('.log-container').scrollHeight);
    await setScroll(page,Math.round(height/2));
    const message = await visibleMessage();
    expect(message).toMatch(/^win-/);
    const selected = rows.filter({hasText:message});
    await selected.locator('.col-chevron').click();
    await expect(selected).toHaveClass(/expanded/);
    await expect(selected.locator('xpath=following-sibling::*[1]')).toHaveClass(/visible/);
    const expandedScroll = await getScroll(page);
    await selected.locator('xpath=following-sibling::*[1]').locator('.field-key').filter({hasText:'service'}).click();
    await expect(page.locator('.log-table-header .col-pinned[data-col="service"]')).toBeVisible();
    await expect(selected).toHaveClass(/expanded/);
    expect(Math.abs((await getScroll(page))-expandedScroll)).toBeLessThanOrEqual(30);
    await setScroll(page,999999);
    await expect(rows.last()).toContainText('win-0360');
    // Expanded rows are retained as sparse islands, not silently collapsed.
    await expect(selected).toHaveClass(/expanded/);
    await setScroll(page,expandedScroll);
    await expect(selected.locator('xpath=following-sibling::*[1]')).toBeVisible();
    await selected.locator('.col-chevron').click();
    await expect(selected).not.toHaveClass(/expanded/);
    expect(Math.abs((await getScroll(page))-expandedScroll)).toBeLessThanOrEqual(30);

    // Keyboard focus and a text selection remain on an existing logical row,
    // even if the scroll window moves away.
    await selected.locator('.row-copy-btn').focus();
    await setScroll(page,999999);
    await expect(selected.locator('.row-copy-btn')).toBeFocused();
    await setScroll(page,expandedScroll);
    await page.locator('.search-editor-input').focus();
    await selected.locator('.col-msg-text').evaluate(el => {
      const range=document.createRange();
      range.selectNodeContents(el);
      const selection=window.getSelection();selection.removeAllRanges();selection.addRange(range);
    });
    await setScroll(page,999999);
    expect(await page.evaluate(() => window.getSelection().toString())).toBe(message);
    await page.evaluate(() => window.getSelection().removeAllRanges());

    // Viewport/density changes should rematerialise the correct logical region.
    await page.setViewportSize({width:390,height:844});
    await page.locator('.density-btn').first().click();
    await setScroll(page,0);
    await expect(rows.first()).toContainText('win-0001');
    expect(await visibleMessage()).toMatch(/^win-/);
    await setScroll(page,999999);
    await expect(rows.last()).toContainText('win-0360');
    expect(await visibleMessage()).toMatch(/^win-/);

    // Auto-follow stays disabled until explicitly enabled; appends preserve scroll.
    await setScroll(page,700);
    const beforeAppend = await getScroll(page);
    proc.stdin.write(lines.slice(n,n+5).join('\n')+'\n');
    await expect(page.locator('.peek-records')).toHaveText('365 records');
    await expect.poll(async()=>Math.abs((await getScroll(page))-beforeAppend)).toBeLessThanOrEqual(15);
    await page.locator('.auto-scroll-checkbox').check();
    await send(n+5,n+10);
    await expect.poll(() => page.evaluate(() => {
      const c=document.querySelector('.log-container');return c.scrollHeight-c.scrollTop-c.clientHeight;
    })).toBeLessThan(5);

    // Query replacement must tear down the window completely.
    await executeSearch(page,'message:"win-0369"');
    await expect(rows).toHaveCount(1);
    await expect(rows.first()).toContainText('win-0369');
    await expect(page.locator('.log-window-spacer')).toHaveCount(0);
    expect(errors).toEqual([]);
  } finally {
    if (proc && proc.exitCode===null && proc.signalCode===null) {
      const exit=once(proc,'exit');proc.kill('SIGTERM');await exit;
    }
    await rm(dir,{recursive:true,force:true});
  }
});
