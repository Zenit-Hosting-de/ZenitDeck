import { expect, test, type Page } from '@playwright/test';
import { apiTokensHandlers, newApiTokensCalls, type ApiTokensCalls } from './api-tokens-mock';
import { mockConnect } from './connect-mock';
import { login } from './services-mock';

/**
 * API tokens (`/api-tokens`, features/api-tokens): list, create with the
 * secret shown once, the "dangerous" flag with a fresh second factor, and
 * revoke after a confirmation.
 */
async function setup(page: Page): Promise<ApiTokensCalls> {
  const calls = newApiTokensCalls();
  await mockConnect(page, apiTokensHandlers(calls));
  await login(page);
  await page.getByRole('link', { name: 'API-Tokens' }).click();
  await expect(page).toHaveURL(/\/api-tokens$/);
  await expect(page.getByRole('heading', { level: 1, name: 'API-Tokens' })).toBeVisible();
  return calls;
}

test('lists tokens and creates one whose secret is shown once', async ({ page }) => {
  const calls = await setup(page);
  const rows = page.getByTestId('api-token-row');
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText('laptop');
  await expect(rows.first()).toContainText('10.0.0.5');

  await page.getByTestId('api-token-create').click();
  const dialog = page.getByRole('dialog', { name: 'API-Token anlegen' });
  await dialog.getByRole('button', { name: 'Token erzeugen' }).click();
  await expect(dialog.getByText('Gib einen Namen ein.')).toBeVisible();
  expect(calls.creates).toHaveLength(0);

  await dialog.getByLabel('Name').fill('Backup-Skript');
  await dialog.getByLabel('Rolle').selectOption({ label: 'Nur lesen' });
  await dialog.getByRole('button', { name: 'Token erzeugen' }).click();

  const result = page.getByRole('dialog', { name: 'Token „Backup-Skript“ angelegt' });
  await expect(result.getByLabel('Token', { exact: true })).toHaveValue(/^zdp_New1/);
  expect(calls.creates).toHaveLength(1);
  expect(calls.creates[0]).toMatchObject({ name: 'Backup-Skript', role: 'ROLE_READONLY' });
  expect(calls.creates[0]['dangerous']).toBeFalsy();
  await result.getByRole('button', { name: 'Fertig' }).click();
  await expect(result).toBeHidden();
  await expect(rows).toHaveCount(2);
});

test('a dangerous token needs a fresh second factor', async ({ page }) => {
  const calls = await setup(page);
  await page.getByTestId('api-token-create').click();
  const dialog = page.getByRole('dialog', { name: 'API-Token anlegen' });
  await dialog.getByLabel('Name').fill('deploy');
  await dialog.getByText('Gefährliche Aktionen erlauben').click();
  await expect(dialog.getByLabel('Gültigkeit')).toHaveValue('8');
  await dialog.getByRole('button', { name: 'Token erzeugen' }).click();

  const totp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await totp.getByLabel('Einmalcode').fill('654321');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toBeHidden();

  await expect(page.getByTestId('token-secret')).toBeVisible();
  expect(calls.totp).toBe(1);
  expect(calls.creates).toHaveLength(2);
  expect(calls.creates[1]).toMatchObject({ name: 'deploy', dangerous: true });
  const ttl = Date.parse(String(calls.creates[1]['expiresAt'])) - Date.now();
  expect(ttl).toBeLessThanOrEqual(8 * 3_600_000);
  await page.getByRole('button', { name: 'Fertig' }).click();
  await expect(page.getByTestId('api-token-dangerous-badge')).toHaveCount(1);
});

test('revokes a token after the confirmation', async ({ page }) => {
  const calls = await setup(page);
  await page.getByRole('button', { name: 'Token laptop widerrufen' }).click();
  const confirm = page.getByRole('dialog', { name: 'Token „laptop“ widerrufen?' });
  await confirm.getByRole('button', { name: 'Widerrufen' }).click();
  await expect(page.getByText('Token laptop widerrufen', { exact: true })).toBeVisible();
  expect(calls.revokes).toEqual(['tok-1']);
  await expect(page.getByTestId('api-token-row')).toHaveCount(0);
  await expect(page.getByText('Keine API-Tokens')).toBeVisible();

  await page.getByRole('switch', { name: 'Widerrufene und abgelaufene zeigen' }).click();
  await expect(page.getByTestId('api-token-state')).toHaveText('Widerrufen');
});
