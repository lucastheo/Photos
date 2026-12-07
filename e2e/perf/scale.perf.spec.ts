import { expect, test } from '@playwright/test';
import { startScaleServer } from '../helpers/seed-scale';
import { waitForImageLoaded, type RunningTestServer } from '../helpers/server';

const PHOTO_COUNT = 1200;

function p95(values: number[]): number {
  const sorted = [...values].sort((a, b) => a - b);
  const idx = Math.max(0, Math.ceil(sorted.length * 0.95) - 1);
  return sorted[idx];
}

test.describe('Phase 6 — Frontend & E2E Scale Performance (1,200+ photos)', () => {
  let server: RunningTestServer & { syncDurationMs: number };

  test.beforeAll(async () => {
    server = await startScaleServer(PHOTO_COUNT);
    console.log(`[perf] Seeded & synced ${PHOTO_COUNT} photos in ${server.syncDurationMs.toFixed(1)} ms`);
  });

  test.afterAll(async () => {
    await server?.stop();
  });

  test('renders 1,200-photo gallery grid, switches filters, scrolls, and navigates lightbox within budgets', async ({ page }) => {
    const renderStart = performance.now();
    await page.goto(server.baseUrl);
    const cards = page.locator('button.photo-card');
    await expect(cards.first()).toBeVisible();
    await waitForImageLoaded(cards.first().locator('img'));
    const initialRenderMs = performance.now() - renderStart;

    const cardCount = await cards.count();
    expect(cardCount).toBeGreaterThanOrEqual(24);
    await expect(page.getByText(`Showing ${PHOTO_COUNT} of ${PHOTO_COUNT} photos`)).toBeVisible();
    await expect(cards.nth(12)).toHaveClass(/deferred-card/);
    await expect(cards.nth(12).locator('img')).toHaveAttribute('loading', 'lazy');
    expect(initialRenderMs).toBeLessThan(3000);

    // Filter switching latency.
    const filterTimings: number[] = [];
    const unseenStart = performance.now();
    await page.getByRole('button', { name: 'Never Seen (0)' }).click();
    await expect(cards.first()).toBeVisible();
    filterTimings.push(performance.now() - unseenStart);

    const folderStart = performance.now();
    await page.getByLabel('Folder filter').selectOption('2026/Album_03');
    await expect(page.getByText(`Showing 120 of ${PHOTO_COUNT} photos`)).toBeVisible();
    filterTimings.push(performance.now() - folderStart);

    const resetStart = performance.now();
    await page.getByRole('button', { name: 'Reset Filters' }).click();
    await expect(page.getByText(`Showing ${PHOTO_COUNT} of ${PHOTO_COUNT} photos`)).toBeVisible();
    filterTimings.push(performance.now() - resetStart);

    // Smooth scroll & pagination check.
    const scrollStart = performance.now();
    await page.evaluate(() => window.scrollTo({ top: document.body.scrollHeight, behavior: 'auto' }));
    await page.getByRole('button', { name: 'Next', exact: true }).click();
    await expect(page.getByText(/Page 2 of/)).toBeVisible();
    await waitForImageLoaded(cards.first().locator('img'));
    const paginationMs = performance.now() - scrollStart;

    // Reset back to page 1 and benchmark Lightbox open + 15 ArrowRight / 5 ArrowLeft transitions.
    await page.getByRole('button', { name: 'Previous', exact: true }).click();
    await expect(page.getByText(/Page 1 of/)).toBeVisible();

    const openStart = performance.now();
    await cards.first().click();
    const dialog = page.locator('dialog#photo-lightbox-dialog[open]');
    await expect(dialog).toBeVisible();
    const lightboxOpenMs = performance.now() - openStart;
    await waitForImageLoaded(dialog.locator('.stage img'));

    const navLatencies: number[] = [lightboxOpenMs];
    let prevTitle = (await dialog.locator('#lightbox-title').innerText()).trim();
    for (let i = 0; i < 15; i += 1) {
      const t0 = performance.now();
      await page.keyboard.press('ArrowRight');
      await expect(dialog.locator('#lightbox-title')).not.toHaveText(prevTitle);
      navLatencies.push(performance.now() - t0);
      prevTitle = (await dialog.locator('#lightbox-title').innerText()).trim();
    }
    for (let i = 0; i < 5; i += 1) {
      const t0 = performance.now();
      await page.keyboard.press('ArrowLeft');
      await expect(dialog.locator('#lightbox-title')).not.toHaveText(prevTitle);
      navLatencies.push(performance.now() - t0);
      prevTitle = (await dialog.locator('#lightbox-title').innerText()).trim();
    }

    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();

    const navP95 = p95(navLatencies);
    console.log(
      `[perf] initialRender=${initialRenderMs.toFixed(1)}ms filterMax=${Math.max(...filterTimings).toFixed(1)}ms pagination=${paginationMs.toFixed(1)}ms lightboxOpen=${lightboxOpenMs.toFixed(1)}ms navP95=${navP95.toFixed(1)}ms`,
    );
    expect(navP95).toBeLessThan(100);
  });
});
