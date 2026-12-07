import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { expect, test } from '@playwright/test';
import { EXAMPLE_PHOTOS_DIR } from '../helpers/fixtures';
import { startTestServer, waitForImageLoaded, type RunningTestServer } from '../helpers/server';

function copyExample(srcRel: string, destDir: string, destRel: string): void {
  const src = path.join(EXAMPLE_PHOTOS_DIR, srcRel);
  const dst = path.join(destDir, destRel);
  fs.mkdirSync(path.dirname(dst), { recursive: true });
  fs.copyFileSync(src, dst);
}

test.describe('Journey 6 — Multi-Path Library Support', () => {
  let server: RunningTestServer;
  let rootsParentDir: string;
  let cameraDir: string;
  let phoneDir: string;

  test.beforeEach(async () => {
    rootsParentDir = fs.mkdtempSync(path.join(os.tmpdir(), 'phototracker-e2e-multi-'));
    cameraDir = path.join(rootsParentDir, 'camera-src');
    phoneDir = path.join(rootsParentDir, 'phone-src');

    copyExample('2026/Vacation/Beach_Sunset.CR3', cameraDir, '2026/Trip/IMG_0042.CR3');
    copyExample('2026/Vacation/Beach_Sunset.jpg', cameraDir, '2026/Trip/IMG_0042.JPG');
    copyExample('2026/Vacation/Mountain_Lake.jpg', cameraDir, '2026/Trip/Mountain_Lake.jpg');

    copyExample('2026/City/Street_Cafe.jpg', phoneDir, 'Street_Cafe.jpg');
    copyExample('2026/Backup/Mountain_Lake_Copy.jpg', phoneDir, 'Backup/Mountain_Lake_Copy.jpg');

    server = await startTestServer({
      authDisabled: true,
      skipSeed: true,
      libraryPath: `camera=${cameraDir}${path.delimiter}phone=${phoneDir}`,
    });
  });

  test.afterEach(async () => {
    await server?.stop();
    if (rootsParentDir) {
      fs.rmSync(rootsParentDir, { recursive: true, force: true });
    }
  });

  test('indexes multiple roots, reports root health/stats, detects cross-root duplicates, and filters by root', async ({ page }) => {
    const healthRes = await fetch(`${server.baseUrl}/api/v1/health`);
    expect(healthRes.status).toBe(200);
    const healthText = await healthRes.text();
    expect(healthText).not.toContain(cameraDir);
    expect(healthText).not.toContain(phoneDir);
    const health = JSON.parse(healthText) as {
      status: string;
      library: string;
      library_roots: Array<{ name: string; status: string }>;
    };
    expect(health.library).toBe('ok');
    expect(health.library_roots).toEqual([
      { name: 'camera', status: 'ok' },
      { name: 'phone', status: 'ok' },
    ]);

    await page.goto(`${server.baseUrl}/library`);
    await page.getByRole('button', { name: 'Re-import / Sync Library' }).click();
    await expect(page.getByRole('status')).toContainText('Sync completed:');

    const rootsSection = page.locator('section', {
      has: page.getByRole('heading', { name: /Configured Library Paths \(2\)/ }),
    });
    await expect(rootsSection).toBeVisible();
    await expect(rootsSection.locator('tbody tr')).toHaveCount(2);
    await expect(rootsSection.locator('tbody tr').nth(0)).toContainText('camera');
    await expect(rootsSection.locator('tbody tr').nth(0)).toContainText(cameraDir);
    await expect(rootsSection.locator('tbody tr').nth(0)).toContainText('Available');
    await expect(rootsSection.locator('tbody tr').nth(1)).toContainText('phone');
    await expect(rootsSection.locator('tbody tr').nth(1)).toContainText(phoneDir);
    await expect(rootsSection.locator('tbody tr').nth(1)).toContainText('Available');

    const dupSection = page.locator('section', {
      has: page.getByRole('heading', { name: /Duplicate Files Inspector \(1\)/ }),
    });
    await expect(dupSection.locator('tbody tr')).toHaveCount(1);
    await expect(dupSection.locator('tbody tr').first()).toContainText('camera/2026/Trip/Mountain_Lake.jpg');
    await expect(dupSection.locator('tbody tr').first()).toContainText('phone/Backup/Mountain_Lake_Copy.jpg');

    await page.getByRole('button', { name: 'Gallery' }).click();
    await expect(page).toHaveURL(new RegExp(`^${server.baseUrl}/?$`));

    const cards = page.locator('button.photo-card');
    await expect(cards).toHaveCount(3);
    for (let i = 0; i < 3; i++) {
      await waitForImageLoaded(cards.nth(i).locator('img'));
    }

    const folderSelect = page.getByLabel('Folder filter');
    await folderSelect.selectOption('camera');
    await expect(cards).toHaveCount(2);
    await expect(cards.filter({ hasText: 'IMG_0042' })).toHaveCount(1);
    await expect(cards.filter({ hasText: 'Mountain_Lake' })).toHaveCount(1);

    await folderSelect.selectOption('phone');
    await expect(cards.filter({ hasText: 'Street_Cafe' })).toHaveCount(1);
    await cards.filter({ hasText: 'Street_Cafe' }).click();

    const dialog = page.locator('dialog[open]');
    await expect(dialog).toBeVisible();
    await waitForImageLoaded(dialog.locator('img'));
  });
});
