import { test } from '@playwright/test';
import { session } from './session.ts';

// Pictures for the README: npm run pictures
test.describe('@pictures', () => {
  test.use({ storageState: session('demo'), viewport: { width: 1280, height: 800 }, contextOptions: { reducedMotion: 'reduce' } });
  const shot = (name: string) => ({ path: `../docs/images/${name}.png` });

  test('board', async ({ page }) => {
    await page.goto('/');
    await page.screenshot(shot('board'));
    await page.emulateMedia({ colorScheme: 'dark' });
    await page.screenshot(shot('board-dark'));
    await page.emulateMedia({ colorScheme: 'light' });
    await page.setViewportSize({ width: 390, height: 844 });
    await page.screenshot(shot('board-phone'));
  });
  test('tender', async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 1000 });
    await page.goto('/tenders/0000000000000000000000000de30005');
    await page.screenshot(shot('tender'));
  });
  test('rule', async ({ page }) => {
    await page.goto('/rules/2');
    await page.getByRole('button', { name: 'Показати, що знайшло б' }).click();
    await page.screenshot(shot('rule'));
  });
  test('calendar and status', async ({ page }) => {
    await page.goto('/calendar?scope=all');
    await page.screenshot(shot('calendar'));
    await page.goto('/status');
    await page.screenshot(shot('status'));
  });
  test('chat', async ({ page }) => {
    await page.setViewportSize({ width: 620, height: 900 });
    await page.goto('http://localhost:18481');
    await page.screenshot(shot('chat'));
  });
});
