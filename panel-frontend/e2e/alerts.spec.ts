import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import {
  alert,
  alertHandlers,
  login,
  newCalls,
  type AlertCalls,
  type AlertMockOptions,
} from './alerts-mock';

/**
 * "Alarme": firing/resolved lists with live updates, acknowledge and
 * silence, rules and channels management, role-aware UI.
 *
 * The tests open `/alerts` (ALERTS_ROUTES).
 */

async function setup(page: Page, options: AlertMockOptions): Promise<AlertCalls> {
  const calls = newCalls();
  await mockConnect(page, alertHandlers(options, calls));
  await login(page);
  return calls;
}

async function openAlerts(page: Page, sub = ''): Promise<void> {
  await page.goto(`/alerts${sub}`);
  await expect(page.getByRole('navigation', { name: 'Bereiche der Alarme' })).toBeVisible();
  await expect(page.getByRole('heading', { level: 1, name: 'Alarme' })).toBeVisible();
}

const openRows = (page: Page) => page.getByTestId('alerts-open').getByTestId('alert-row');

test('operator sees live alerts, acknowledges and silences', async ({ page }) => {
  const calls = await setup(page, {
    role: 'ROLE_OPERATOR',
    watch: (call) =>
      call === 1
        ? [
            {
              type: 'ALERT_EVENT_TYPE_FIRING',
              alert: alert('a3', {
                ruleId: 'r-offline',
                ruleName: 'Server offline',
                serverId: 'srv-2',
                serverName: 'db-01',
                value: 0,
              }),
            },
          ]
        : [],
  });
  await openAlerts(page);

  // Snapshot plus the live event; most severe first.
  await expect(openRows(page)).toHaveCount(3);
  await expect(openRows(page).first()).toContainText('Kritisch');
  const disk = openRows(page).filter({ hasText: 'Platte voll' });
  await expect(disk).toContainText('Warnung');
  await expect(disk).toContainText('93 %');
  await expect(disk).toContainText('mountpoint /var');
  await expect(openRows(page).filter({ hasText: 'Server offline' })).toContainText('db-01');
  await expect(page.getByTestId('alerts-resolved').getByTestId('resolved-row')).toHaveCount(1);
  await expect(page.getByTestId('alerts-live')).toBeVisible();
  expect(calls.watches).toBeGreaterThanOrEqual(1);
  // Header badge of the shell: two firing critical alerts.
  const badge = page.getByTestId('alert-badge');
  await expect(badge).toHaveText('2');
  await expect(badge).toHaveAttribute('aria-label', '2 kritische Alarme aktiv');

  // Acknowledge with a comment.
  await page.getByRole('button', { name: 'Bestätigen: CPU hoch, web-01' }).click();
  const ack = page.getByRole('dialog', { name: 'Alarm „CPU hoch“ bestätigen?' });
  await ack.getByLabel('Kommentar').fill('Ich schaue nach');
  await ack.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(page.getByText('Alarm „CPU hoch“ wurde bestätigt')).toBeVisible();
  expect(calls.acks).toEqual([{ alertId: 'a1', comment: 'Ich schaue nach' }]);
  await expect(openRows(page).filter({ hasText: 'web-01' })).toContainText('Bestätigt von ada');
  await expect(page.getByRole('button', { name: 'Bestätigen: CPU hoch, web-01' })).toHaveCount(0);

  // Silence the disk alert on db-01 for 4 hours.
  await page.getByRole('button', { name: 'Stummschalten: Platte voll, db-01' }).click();
  const silence = page.getByRole('dialog', { name: 'Alarm „Platte voll“ stummschalten' });
  await silence.getByLabel('Dauer').selectOption({ label: '4 Stunden' });
  await silence.getByLabel('Kommentar').fill('Aufräumen läuft');
  await silence.getByRole('button', { name: 'Stummschalten' }).click();
  await expect(page.getByText(/Alarm „Platte voll“ ist stumm bis/)).toBeVisible();
  expect(calls.silences).toHaveLength(1);
  expect(calls.silences[0]).toMatchObject({
    ruleId: 'r-disk',
    serverId: 'srv-2',
    comment: 'Aufräumen läuft',
  });
  const until = Date.parse(String(calls.silences[0]?.['until']));
  expect(until - Date.now()).toBeGreaterThan(3.9 * 3600_000);
  await expect(disk).toContainText('Stumm bis');
  await expect(page.getByTestId('alerts-silences')).toContainText('Platte voll auf db-01');

  // End the silence from the row.
  await page.getByRole('button', { name: 'Stummschaltung aufheben: Platte voll, db-01' }).click();
  await expect(page.getByText('Stummschaltung wurde beendet')).toBeVisible();
  expect(calls.deletedSilences).toEqual(['s1']);
});

test('read-only users see alerts, rules and channels without actions', async ({ page }) => {
  await setup(page, { role: 'ROLE_READONLY' });
  await openAlerts(page);
  await expect(openRows(page)).toHaveCount(2);
  await expect(page.getByRole('button', { name: /^Bestätigen/ })).toHaveCount(0);
  await expect(page.getByRole('button', { name: /^Stummschalten/ })).toHaveCount(0);

  await page.getByRole('link', { name: 'Regeln' }).click();
  await expect(page).toHaveURL(/\/alerts\/regeln$/);
  await expect(page.getByTestId('rule-row')).toHaveCount(2);
  await expect(page.getByTestId('rule-row').first()).toContainText('CPU > 90 % für 5 min');
  await expect(page.getByRole('button', { name: 'Regel anlegen' })).toHaveCount(0);

  await page.getByRole('link', { name: 'Kanäle' }).click();
  await expect(page.getByTestId('channel-row')).toHaveCount(2);
  await expect(page.getByRole('button', { name: /Testnachricht/ })).toHaveCount(0);
});

test('admin creates a rule with condition-dependent fields', async ({ page }) => {
  const calls = await setup(page, { role: 'ROLE_ADMIN' });
  await openAlerts(page, '/regeln');

  await page.getByRole('button', { name: 'Regel anlegen' }).first().click();
  const dialog = page.getByRole('dialog', { name: 'Regel anlegen' });

  // Empty name is rejected on submit.
  await dialog.getByRole('button', { name: 'Anlegen' }).click();
  await expect(dialog.getByText('Gib der Regel einen Namen.')).toBeVisible();
  expect(calls.createdRules).toEqual([]);

  await dialog.getByLabel('Name', { exact: true }).fill('Nginx down');
  await dialog
    .getByLabel('Art', { exact: true })
    .selectOption({ label: 'systemd-Unit fehlgeschlagen' });
  await expect(dialog.getByLabel('Schwellwert (%)')).toHaveCount(0);
  await dialog.getByLabel('Unit-Muster').fill('nginx.service, php*-fpm.service');
  await dialog.getByLabel('Schwere').selectOption({ label: 'Kritisch' });
  await dialog.getByLabel('Auswahl der Server').selectOption({ label: 'Server mit Labels' });
  await dialog.getByRole('button', { name: 'Label hinzufügen' }).click();
  await dialog.getByLabel('Schlüssel').first().fill('env');
  await dialog.getByLabel('Wert').first().fill('prod');
  await dialog.getByText('Discord #alerts').click();
  await dialog.getByLabel('Erinnerung (Sekunden)').fill('0');
  await dialog.getByRole('button', { name: 'Anlegen' }).click();

  await expect(page.getByText('Regel „Nginx down“ wurde angelegt')).toBeVisible();
  expect(calls.createdRules).toHaveLength(1);
  expect(calls.createdRules[0]).toMatchObject({
    name: 'Nginx down',
    severity: 'ALERT_SEVERITY_CRITICAL',
    channelIds: ['ch-discord'],
    scope: { labels: { match: { env: 'prod' } } },
    condition: { unitFailed: { unitPatterns: ['nginx.service', 'php*-fpm.service'] } },
  });
  await expect(page.getByTestId('rule-row').filter({ hasText: 'Nginx down' })).toContainText(
    'Unit fehlgeschlagen: nginx.service, php*-fpm.service',
  );
});

test('admin edits a channel: secrets stay write-only, test message', async ({ page }) => {
  const calls = await setup(page, {
    role: 'ROLE_ADMIN',
    testResult: { ok: false, error: '535 auth failed' },
  });
  await openAlerts(page, '/kanaele');

  const mail = page.getByTestId('channel-row').filter({ hasText: 'Ops-Mail' });
  await mail.getByRole('button', { name: 'Testnachricht senden: Ops-Mail' }).click();
  await expect(page.getByText(/535 auth failed/)).toBeVisible();
  expect(calls.tests).toEqual(['ch-mail']);

  await mail.getByRole('button', { name: 'Aktionen für Kanal Ops-Mail' }).click();
  await page.getByRole('menuitem', { name: 'Bearbeiten' }).click();
  const dialog = page.getByRole('dialog', { name: 'Kanal „Ops-Mail“ bearbeiten' });
  await expect(dialog.getByTestId('secret-password')).toContainText('Gesetzt');
  await expect(dialog.getByLabel('Passwort', { exact: true })).toHaveCount(0);

  await dialog.getByRole('button', { name: 'Ersetzen: Passwort' }).click();
  await dialog.getByRole('button', { name: 'Speichern' }).click();
  await expect(dialog.getByText('Dieser Wert wird benötigt.')).toBeVisible();
  await dialog.getByLabel('Passwort', { exact: true }).fill('n3u-geheim');
  await dialog.getByLabel('Empfänger').fill('ops@example.org, oncall@example.org');
  await dialog.getByRole('button', { name: 'Speichern' }).click();

  await expect(page.getByText('Kanal „Ops-Mail“ wurde gespeichert')).toBeVisible();
  expect(calls.updatedChannels[0]).toMatchObject({
    id: 'ch-mail',
    smtp: { password: 'n3u-geheim', to: ['ops@example.org', 'oncall@example.org'] },
  });
  await expect(mail).toContainText('ops@example.org, oncall@example.org');
});
