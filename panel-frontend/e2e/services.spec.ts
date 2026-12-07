import { expect, test, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, mockConnect } from './connect-mock';
import {
  entry,
  login,
  servicesHandlers,
  unit,
  type ServicesCalls,
  type ServicesMockOptions,
} from './services-mock';

/**
 * "Dienste" of a server: unit table, row actions with confirmation, unit
 * details with journal, "load older" and live follow.
 *
 * The tests open the routed page `/servers/:id/dienste` (ServicesPage).
 */
const UNITS = [
  unit('nginx.service', 'active', 'running', 'enabled', 'A high performance web server'),
  unit(
    'cron.service',
    'failed',
    'failed',
    'enabled',
    'Regular background program processing daemon',
  ),
  unit('apt-daily.timer', 'inactive', 'dead', 'disabled', 'Daily apt download activities'),
];

async function setup(
  page: Page,
  options: Partial<ServicesMockOptions> = {},
): Promise<ServicesCalls> {
  const calls: ServicesCalls = { control: [], queries: [], follows: [], lists: 0 };
  await mockConnect(page, servicesHandlers({ units: UNITS, ...options }, calls));
  await login(page);
  return calls;
}

async function openServices(page: Page): Promise<void> {
  await page.goto('/servers/srv-1/dienste');
  await expect(page).toHaveURL(/\/servers\/srv-1\/dienste$/);
  await expect(page.getByRole('heading', { level: 1, name: 'Dienste' })).toBeVisible();
}

const unitNames = (page: Page) => page.locator('tbody tr td:first-child');

test('lists, filters and controls units', async ({ page }) => {
  const calls = await setup(page);
  await openServices(page);

  await expect(unitNames(page)).toHaveText(['apt-daily.timer', 'cron.service', 'nginx.service']);
  const nginx = page.getByRole('row', { name: /nginx\.service/ });
  await expect(nginx).toContainText('Aktiv (running)');
  await expect(nginx).toContainText('Aktiviert');
  await expect(page.getByRole('row', { name: /cron\.service/ })).toContainText('Fehlgeschlagen');

  // State filter and search.
  await page
    .getByRole('group', { name: 'Zustand' })
    .getByRole('button', { name: 'Fehlgeschlagen' })
    .click();
  await expect(unitNames(page)).toHaveText(['cron.service']);
  await page.getByRole('group', { name: 'Zustand' }).getByRole('button', { name: 'Alle' }).click();
  await page.getByLabel('Units durchsuchen').fill('apt');
  await expect(unitNames(page)).toHaveText(['apt-daily.timer']);
  await page.getByLabel('Units durchsuchen').fill('');

  // Sorting by state puts the failed unit first.
  await page.getByRole('button', { name: 'Zustand', exact: true }).click();
  await expect(unitNames(page).first()).toHaveText('cron.service');

  // Stop needs a confirmation; cancelling does nothing.
  await page.getByRole('button', { name: 'Aktionen für nginx.service' }).click();
  await page.getByRole('menuitem', { name: 'Stoppen' }).click();
  const dialog = page.getByRole('dialog', { name: 'nginx.service stoppen?' });
  await expect(dialog).toBeVisible();
  await dialog.getByRole('button', { name: 'Abbrechen' }).click();
  expect(calls.control).toEqual([]);

  await page.getByRole('button', { name: 'Aktionen für nginx.service' }).click();
  await page.getByRole('menuitem', { name: 'Stoppen' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Stoppen' }).click();
  await expect(page.getByText('nginx.service wurde gestoppt')).toBeVisible();
  await expect(page.getByRole('row', { name: /nginx\.service/ })).toContainText('Inaktiv (dead)');
  expect(calls.control).toEqual([{ unit: 'nginx.service', op: 'UNIT_OPERATION_STOP' }]);

  // Start needs no confirmation.
  await page.getByRole('button', { name: 'Aktionen für apt-daily.timer' }).click();
  await page.getByRole('menuitem', { name: 'Starten' }).click();
  await expect(page.getByText('apt-daily.timer wurde gestartet')).toBeVisible();
  expect(calls.control[1]).toEqual({ unit: 'apt-daily.timer', op: 'UNIT_OPERATION_START' });
});

test('shows unit details, journal, older entries and the live follow', async ({ page }) => {
  const calls = await setup(page, {
    follow: (call) =>
      call === 1
        ? new ConnectStream([
            {
              entries: [entry(3, 'config reloaded', 5), entry(4, 'live line from stream', 4)],
              dropped: '2',
            },
          ])
        : new ConnectStream([]),
  });
  await openServices(page);

  await page.getByRole('button', { name: 'Details zu nginx.service anzeigen' }).click();
  const detail = page.getByTestId('unit-detail');
  await expect(detail.getByRole('heading', { name: 'Status von nginx.service' })).toBeVisible();
  await expect(detail).toContainText('12 MiB');
  await expect(detail).toContainText('Neustarts');
  // The table takes over memory and restarts from the details.
  await expect(page.getByRole('row', { name: /nginx\.service/ })).toContainText('12 MiB');

  const log = detail.getByRole('log', { name: 'Protokolleinträge: nginx.service' });
  await expect(log).toContainText('worker process crashed');
  await expect(
    log.getByTestId('log-line').filter({ hasText: 'worker process crashed' }),
  ).toContainText('err');

  // Live follow starts by itself in the details; duplicates of the backlog are dropped.
  await expect(log).toContainText('live line from stream');
  await expect(log.getByTestId('log-line').filter({ hasText: 'config reloaded' })).toHaveCount(1);
  await expect(detail.getByTestId('journal-dropped')).toContainText('2 Einträge');
  expect(calls.follows[0]).toMatchObject({
    serverId: 'srv-1',
    unit: 'nginx.service',
    backlog: 100,
  });

  // Older entries before the oldest one.
  await detail.getByRole('button', { name: 'Ältere Einträge laden' }).click();
  await expect(log.getByTestId('log-line').first()).toContainText('older line 1');
  expect(calls.queries.some((q) => q['until'])).toBe(true);

  // Filter by priority reloads the journal.
  await detail.getByLabel('Priorität').selectOption({ label: 'Fehler und wichtiger' });
  await expect.poll(() => calls.queries.at(-1)?.['maxPriority']).toBe(3);
});

test('maps an offline server and a denied action to readable errors', async ({ page }) => {
  await setup(page, {
    control: (_unit, op) =>
      op === 'UNIT_OPERATION_RESTART'
        ? new ConnectFailure('unavailable', 'server is not connected', 503)
        : new ConnectFailure('failed_precondition', 'rejected by agent policy', 400),
  });
  await openServices(page);

  await page.getByRole('button', { name: 'Aktionen für nginx.service' }).click();
  await page.getByRole('menuitem', { name: 'Neu starten' }).click();
  await expect(page.getByText('Der Server ist nicht verbunden.', { exact: false })).toBeVisible();

  await page.getByRole('button', { name: 'Aktionen für nginx.service' }).click();
  await page.getByRole('menuitem', { name: 'Neu laden' }).click();
  await expect(
    page.getByText('Der Agent hat die Aktion abgelehnt', { exact: false }),
  ).toBeVisible();
});

test('shows the policy notice and requests nothing when the agent disables services', async ({
  page,
}) => {
  const calls = await setup(page, { capabilities: { services: false, terminal: true } });
  await openServices(page);

  const notice = page.getByTestId('services-policy');
  await expect(notice).toContainText(
    'Die lokale Richtlinie des Agents erlaubt auf diesem Server keine Dienste.',
  );
  await expect(notice).toContainText('policy.services');
  await expect(page.getByLabel('Units durchsuchen')).toHaveCount(0);
  await expect(page.getByRole('heading', { name: 'Systemprotokoll' })).toHaveCount(0);
  expect(calls.lists).toBe(0);
  expect(calls.queries).toEqual([]);
  expect(calls.follows).toEqual([]);
});
