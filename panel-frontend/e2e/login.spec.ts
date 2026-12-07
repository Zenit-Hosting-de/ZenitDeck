import { expect, test } from '@playwright/test';
import { ConnectFailure, mockConnect } from './connect-mock';

const user = { id: 'u1', username: 'admin', displayName: 'Ada Admin', role: 'ROLE_ADMIN' };

test('login with password and TOTP leads to the server list', async ({ page }) => {
  const requests: string[] = [];
  await mockConnect(page, {
    'AuthService/Me': () => new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': (body) => {
      requests.push(`login:${JSON.stringify(body)}`);
      return { mfaRequired: true };
    },
    'AuthService/VerifyTotp': (body) => {
      requests.push(`totp:${JSON.stringify(body)}`);
      return { user };
    },
    'ServerService/ListServers': () => ({
      servers: [
        {
          id: 'srv-1',
          name: 'web-01',
          status: 'SERVER_STATUS_ONLINE',
          labels: { env: 'prod' },
          agentVersion: '0.1.0',
          lastSeenAt: new Date().toISOString(),
          inventory: { osName: 'Debian GNU/Linux', osVersion: '13', kernel: '6.12.0', arch: 'amd64' },
        },
      ],
    }),
  });

  await page.goto('/');
  await expect(page).toHaveURL(/\/login\?redirect=%2Fservers/);
  await expect(page.getByRole('heading', { level: 1, name: 'Anmelden' })).toBeVisible();

  // Empty submit shows the field errors from the Signal Form schema.
  await page.getByRole('button', { name: 'Weiter' }).click();
  await expect(page.getByText('Gib deinen Benutzernamen ein.')).toBeVisible();

  await page.getByLabel('Benutzername').fill('admin');
  await page.getByLabel('Passwort').fill('geheim');
  await page.getByRole('button', { name: 'Weiter' }).click();

  await expect(page.getByRole('heading', { level: 1, name: 'Einmalcode eingeben' })).toBeVisible();
  await page.getByLabel('Einmalcode').fill('123456');
  await page.getByRole('button', { name: 'Anmelden' }).click();

  await expect(page).toHaveURL(/\/servers$/);
  await expect(page.getByRole('heading', { level: 1, name: 'Server' })).toBeVisible();
  await expect(page.getByRole('link', { name: 'web-01' })).toBeVisible();
  await expect(page.getByRole('cell', { name: 'env=prod' })).toBeVisible();
  expect(requests).toEqual([
    'login:{"username":"admin","password":"geheim"}',
    'totp:{"code":"123456"}',
  ]);
});

test('wrong password shows an alert', async ({ page }) => {
  await mockConnect(page, {
    'AuthService/Me': () => new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => new ConnectFailure('unauthenticated', 'bad credentials', 401),
  });
  await page.goto('/login');
  await page.getByLabel('Benutzername').fill('admin');
  await page.getByLabel('Passwort').fill('falsch');
  await page.getByRole('button', { name: 'Weiter' }).click();
  await expect(page.getByText('Benutzername oder Passwort stimmen nicht.', { exact: false })).toBeVisible();
});
