import { readFile } from 'node:fs/promises';
import { expect, test } from '@playwright/test';
import { session } from './session.ts';

test.use({ storageState: session('demo') });

test('a rule is checked, saved, and explains what it found', async ({ page }) => {
  await page.goto('/rules/new');
  await expect(page.getByRole('button', { name: 'Зберегти правило' })).toHaveCount(0);
  await page.getByLabel('Назва').fill('Пальне');
  await page.getByLabel('Шукати слова').fill('дизельного палива\nбензин');
  await page.getByRole('button', { name: 'Показати, що знайшло б' }).click();

  const preview = page.locator('#preview');
  await expect(preview.locator('.score b')).toHaveText('1');
  await expect(preview.locator('mark').first()).toHaveText('Дизельне паливо');
  await expect(preview.locator('.zero')).toContainText('бензин');

  await page.getByRole('button', { name: 'Зберегти правило' }).click();
  await expect(page.getByRole('status')).toBeVisible();
  await page.goto('/?q=паливом');
  await expect(page.locator('.row')).toHaveCount(1);
  await expect(page.locator('.row .why')).toContainText('Пальне');
});

test('taking a tender puts it into the calendar and its file', async ({ page }) => {
  await page.goto('/?q=канцелярських');
  await page.getByRole('button', { name: 'Беремо' }).click();
  await expect(page).toHaveURL(/q=.*ok=taken/);
  await expect(page.getByText('За цими фільтрами нічого немає')).toBeVisible();

  await page.goto('/?tab=taken&q=канцелярських');
  await expect(page.locator('.row')).toContainText('Відповідає: Олена Вигадана');
  await page.getByRole('link', { name: 'Канцелярські товари на перше півріччя' }).click();
  await page.getByLabel('Нова нотатка').fill('Перший рядок\n<b>другий</b>');
  await page.getByRole('button', { name: 'Додати нотатку' }).click();
  await expect(page.locator('.log .note')).toHaveText('Перший рядок\n<b>другий</b>');

  await page.goto('/calendar');
  const [download] = await Promise.all([page.waitForEvent('download'), page.getByRole('link', { name: 'Завантажити .ics' }).click()]);
  const text = (await readFile(await download.path(), 'utf8')).replaceAll('\r\n ', '');
  expect(text).toContain('Канцелярські товари на перше півріччя');
});

test('the second of two colleagues sees the first decision', async ({ page, browser }) => {
  const other = await browser.newContext({ storageState: session('colleague') });
  const theirs = await other.newPage();
  const path = '/tenders/0000000000000000000000000de30008';
  await Promise.all([page.goto(path), theirs.goto(path)]);
  await page.locator('#who').selectOption({ label: 'Олена Вигадана' });
  await page.getByRole('button', { name: 'Беремо' }).click();
  await expect(page.locator('.crumb')).toContainText('Беремо');
  await theirs.getByRole('button', { name: 'Not for us' }).click();
  await expect(theirs.getByRole('alert')).toBeVisible();
  await expect(theirs.locator('.crumb')).toContainText('Taken');
  await other.close();
});

test('buttons under a message change the board', async ({ page }) => {
  const title = 'Ноутбуки та миші для центру надання послуг';
  await page.goto('http://localhost:18481');
  await page.locator('article', { hasText: title }).locator('+ form').getByRole('button', { name: 'Не цікаво' }).click();
  await expect(async () => {
    await page.goto('/?tab=dismissed&q=миша');
    await expect(page.locator('.row')).toHaveCount(1, { timeout: 500 });
  }).toPass();
  await page.getByRole('link', { name: title }).click();
  await expect(page.locator('.log')).toContainText('Відділ продажу');
});

test('a message without an answer waits for a person', async ({ page }) => {
  await page.goto('/status');
  const doubt = page.locator('.doubts li', { hasText: 'Папір копіювальний білий' });
  await doubt.getByRole('button', { name: 'Дійшло' }).click();
  await expect(page.getByRole('status')).toBeVisible();
  await expect(doubt).toHaveCount(0);
  await page.goto('http://localhost:18481');
  await expect(page.locator('article', { hasText: /^🆕 Новий тендер\s+Папір копіювальний білий/ })).toHaveCount(1);
});

test('a mistake keeps what was typed and moves the cursor to the field', async ({ page }) => {
  await page.goto('/rules/new');
  await page.getByLabel('Назва').fill('Коди');
  await page.getByLabel('Коди ДК 021').fill('301');
  await page.getByRole('button', { name: 'Показати, що знайшло б' }).click();
  const field = page.getByLabel('Коди ДК 021');
  await expect(field).toHaveValue('301');
  await expect(field).toBeFocused();
  await expect(field).toHaveAccessibleDescription(/восьми цифр/);
});

test('everything works from the keyboard and without scripts', async ({ browser }) => {
  const context = await browser.newContext({ storageState: session('demo'), javaScriptEnabled: false });
  const page = await context.newPage();
  await page.goto('/');
  await page.keyboard.press('Tab');
  await expect(page.getByRole('link', { name: 'До змісту' })).toBeFocused();
  await page.keyboard.press('Enter');
  await page.keyboard.press('Tab');
  await expect(page.locator('.tabs a').first()).toBeFocused();
  await context.close();
});
