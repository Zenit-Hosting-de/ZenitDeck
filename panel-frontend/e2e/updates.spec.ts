import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import {
  login,
  newCalls,
  updatesHandlers,
  type UpdatesCalls,
  type UpdatesMockOptions,
} from './updates-mock';

/**
 * Updates: the per-server tab (table, filter, install dialog, job progress,
 * reboot with typed name and fresh second factor) and the fleet overview
 * (label filter, bulk refresh).
 *
 * The tests open the routed pages `/servers/:id/updates` (UpdatesPage) and
 * `/updates` (FleetUpdates).
 */
async function setup(page: Page, options: UpdatesMockOptions = {}): Promise<UpdatesCalls> {
  const calls = newCalls();
  await mockConnect(page, updatesHandlers(calls, options));
  await login(page);
  return calls;
}

async function open(page: Page, path: string): Promise<void> {
  await page.goto(path);
  await expect(page).toHaveURL(new RegExp(`${path}$`));
  await expect(page.getByRole('heading', { level: 1, name: 'Updates' })).toBeVisible();
}

const packageNames = (page: Page) => page.getByTestId('package-name');

test('lists updates, installs selected packages scheduled and follows the job', async ({
  page,
}) => {
  const calls = await setup(page);
  await open(page, '/servers/srv-1/updates');

  // Security updates first, most severe first.
  await expect(packageNames(page)).toHaveText(['linux-image-amd64', 'openssl', 'curl']);
  const openssl = page.getByRole('row', { name: /openssl/ });
  await expect(openssl).toContainText('Sicherheit');
  await expect(openssl).toContainText('Schweregrad high');
  await expect(page.getByTestId('refreshed-at')).toContainText('vor 5 Minuten');

  // Reboot alert with reason and running kernel.
  const alert = page.getByTestId('reboot-alert');
  await expect(alert).toContainText('Der Server muss neu gestartet werden.');
  await expect(alert).toContainText('linux-image-6.1.0-20-amd64');
  await expect(alert).toContainText('Laufender Kernel: 6.1.0-18-amd64');

  // View filter.
  await page
    .getByRole('group', { name: 'Anzeige' })
    .getByRole('button', { name: 'Nur Sicherheit' })
    .click();
  await expect(packageNames(page)).toHaveText(['linux-image-amd64', 'openssl']);
  await page.getByRole('group', { name: 'Anzeige' }).getByRole('button', { name: 'Alle' }).click();

  // Select one package and install it scheduled.
  await page.getByLabel('openssl auswählen').check();
  await expect(page.getByTestId('updates-selected')).toHaveText('1 Paket ausgewählt');
  await page.getByTestId('action-install').click();
  const dialog = page.getByRole('dialog', { name: 'Updates auf web-01 installieren' });
  await expect(dialog.getByRole('radio', { name: /Ausgewählte Pakete/ })).toBeChecked();
  await dialog.getByText('Nicht mehr benötigte Abhängigkeiten entfernen').click();
  await dialog.getByRole('button', { name: 'Geplant' }).click();
  const start = new Date(Date.now() + 2 * 3600_000);
  const pad = (n: number) => String(n).padStart(2, '0');
  const local = `${start.getFullYear()}-${pad(start.getMonth() + 1)}-${pad(start.getDate())}T${pad(start.getHours())}:${pad(start.getMinutes())}`;
  await dialog.getByLabel('Startzeit').fill(local);
  await dialog.getByRole('button', { name: 'Installation planen' }).click();
  await expect(dialog).toBeHidden();

  await expect.poll(() => calls.install.length).toBe(1);
  const req = calls.install[0];
  expect(req['mode']).toBe('INSTALL_MODE_NAMES');
  expect(req['names']).toEqual(['openssl']);
  expect(req['autoremove']).toBe(true);
  expect(req['rebootPolicy']).toBe('REBOOT_POLICY_NEVER');
  expect(Math.abs(Date.parse(req['scheduleAt'] as string) - start.getTime())).toBeLessThan(60_000);

  // Live job view.
  const job = page.getByTestId('job-progress');
  await expect(job.getByTestId('job-state')).toHaveText('Erfolgreich');
  await expect(job.getByTestId('log-line')).toHaveCount(4);
  await expect(job).toContainText('apt-get update (40 %)');
  await expect(job).toContainText('Updates installieren: erfolgreich abgeschlossen.');

  // Refresh starts a job, too.
  await page.getByTestId('action-refresh').click();
  await expect.poll(() => calls.refresh).toEqual(['srv-1']);
  await expect(page.getByTestId('job-progress')).toContainText('Paketlisten aktualisieren');
});

test('reboots after the typed server name and a fresh TOTP code', async ({ page }) => {
  const calls = await setup(page, { freshMfaForReboot: true });
  await open(page, '/servers/srv-1/updates');

  await page.getByTestId('action-reboot').click();
  const confirm = page.getByRole('dialog', { name: 'web-01 neu starten?' });
  const go = confirm.getByRole('button', { name: 'Neu starten' });
  await expect(go).toBeDisabled();
  await confirm.getByLabel('Zur Bestätigung den Servernamen eingeben').fill('web-01');
  await go.click();

  const totp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await totp.getByLabel('Einmalcode').fill('111111');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toContainText('Der Code ist falsch oder abgelaufen.');
  await totp.getByLabel('Einmalcode').fill('654321');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toBeHidden();

  await expect.poll(() => calls.reboot.length).toBe(2);
  expect(calls.reboot.map((r) => r['confirmName'])).toEqual(['web-01', 'web-01']);
  expect(calls.totp).toBe(2);
  await expect(page).toHaveURL(/\/servers\/srv-1\/updates$/);
  await expect(page.getByTestId('job-progress')).toContainText('Neustart');
});

test('fleet overview with label filter and bulk refresh', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/updates');

  const rows = page.getByTestId('fleet-row');
  await expect(rows).toHaveCount(3);
  await expect(rows.first()).toContainText('web-01');
  await expect(page.getByRole('row', { name: /web-01/ })).toContainText('Erforderlich');
  await expect(page.getByRole('row', { name: /mail-01/ })).toContainText('Getrennt');

  await page.getByLabel('Nach Labels filtern').fill('env=prod');
  await expect(rows).toHaveCount(2);
  await expect
    .poll(() => calls.list.some((l) => JSON.stringify(l['labels']) === '{"env":"prod"}'))
    .toBe(true);

  await page.getByLabel('mail-01 auswählen').check();
  await expect(page.getByTestId('fleet-selected')).toHaveText('1 Server ausgewählt');
  await page.getByRole('button', { name: 'Paketlisten aktualisieren' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Aktualisieren' }).click();
  await expect.poll(() => calls.refresh).toEqual(['srv-3']);
  await expect(page.getByText('Aktualisierung für 1 Server angestoßen.')).toBeVisible();
});

test('shows the policy notice and hides all actions when the agent disables packages', async ({
  page,
}) => {
  const calls = await setup(page, { capabilities: { packages: false, services: true } });
  await open(page, '/servers/srv-1/updates');

  const notice = page.getByTestId('updates-policy');
  await expect(notice).toContainText(
    'Die lokale Richtlinie des Agents erlaubt auf diesem Server keine Paketverwaltung.',
  );
  await expect(notice).toContainText('policy.packages');
  for (const action of ['refresh', 'install', 'reboot']) {
    await expect(page.getByTestId(`action-${action}`)).toHaveCount(0);
  }
  await expect(packageNames(page)).toHaveCount(0);
  expect(calls.list).toEqual([]);
});
