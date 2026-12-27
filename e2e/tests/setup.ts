import { expect, test } from '@playwright/test';
import { session } from './session.ts';

test('sign in once and wait for the demo to finish its story', async ({ browser }) => {
  for (const login of ['demo', 'colleague']) {
    const page = await browser.newPage();
    await page.goto('/login');
    // The demo invents a password at every start and shows it on this page.
    const password = (await page.getByText('password:').textContent())!.split('password:')[1]!.trim();
    await page.locator('#login').fill(login);
    await page.locator('#password').fill(password);
    await page.keyboard.press('Enter');
    await expect(page).toHaveURL('/');
    await page.context().storageState({ path: session(login) });
    if (login === 'demo') {
      await expect(async () => {
        await page.goto('/?q=електронного+архіву');
        await expect(page.locator('.row')).toHaveCount(1, { timeout: 500 });
      }).toPass({ timeout: 100_000 });
    }
    await page.close();
  }
});
