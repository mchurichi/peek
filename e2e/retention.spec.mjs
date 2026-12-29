import { test, expect } from '@playwright/test'
import { startServer, stopServer, portForTestFile } from './helpers.mjs'

test('cached storage warning reflects pressure and clears without rebuilding the log view', async ({page}, info) => {
  const port = portForTestFile(info)
  const proc = await startServer(port, {rows: 20})
  let pressure = true
  try {
    await page.route('**/retention', route => route.fulfill({json:pressure?{
      pressure:true,reason:'database allocation above admission watermark',target_bytes:8388608,physical_bytes:29360128
    }:{pressure:false,target_bytes:8388608,physical_bytes:5242880}}))
    await page.goto('http://localhost:'+port)
    await expect(page.locator('.storage-warning')).toHaveText('Storage paused')
    await expect(page.locator('.storage-warning')).toHaveAttribute('title','database allocation above admission watermark')
    await expect(page.locator('.log-row')).toHaveCount(20)
    pressure=false
    await expect(page.locator('.storage-warning')).toBeHidden({timeout:10000})
    await expect(page.locator('.log-row')).toHaveCount(20)
  } finally {
    await stopServer(proc)
  }
})
