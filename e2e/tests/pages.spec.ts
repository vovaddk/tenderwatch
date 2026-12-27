import AxeBuilder from '@axe-core/playwright';
import { expect, test } from '@playwright/test';
import { session } from './session.ts';

const server = '0000000000000000000000000de30005'; // a taken tender with a history
const hostile = '0000000000000000000000000de3000a'; // its title contains a script
const pages = ['/', '/?tab=taken', '/?tab=all&past=1', '/?q=немає+такого', `/tenders/${server}`, `/tenders/${hostile}`, '/calendar?scope=all',
  '/rules', '/rules/new', '/rules/1', '/channels', '/channels/1', '/channels/new', '/status', '/settings', '/nothing-here'];

for (const [login, lang, colorScheme] of [['demo', 'uk', 'light'], ['colleague', 'en', 'dark']] as const) {
  test.describe(`${lang}, ${colorScheme}`, () => {
    test.use({ storageState: session(login), colorScheme });
    for (const path of pages) {
      test(path, async ({ page }) => {
        const trouble: string[] = [];
        page.on('pageerror', (e) => trouble.push(e.message));
        page.on('dialog', (d) => { trouble.push(`dialog: ${d.message()}`); void d.dismiss(); });
        page.on('console', (m) => { if (m.type() === 'error' && !(path === '/nothing-here' && m.text().includes('404'))) trouble.push(m.text()); });
        await page.goto(path);
        await expect(page.locator('html')).toHaveAttribute('lang', lang);
        await expect(page.locator('h1')).toHaveCount(1);
        await page.evaluate(() => document.fonts.ready);
        const spare = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
        expect(spare, 'the page scrolls sideways').toBeLessThanOrEqual(0);
        const { violations } = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice']).analyze();
        expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).slice(0, 4).join(' | ')}`)).toEqual([]);
        expect(trouble).toEqual([]);
      });
    }
  });
}

test('the sign-in page', async ({ page }) => {
  await page.goto('/login');
  const { violations } = await new AxeBuilder({ page }).analyze();
  expect(violations.map((v) => v.id)).toEqual([]);
});
