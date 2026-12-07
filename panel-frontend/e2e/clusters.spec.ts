import { expect, test, type Page } from '@playwright/test';
import { mockConnect, type ConnectHandler } from './connect-mock';
import {
  clustersHandlers,
  holdRollout,
  login,
  newCalls,
  type ClustersCalls,
} from './clusters-mock';

/**
 * Logical clusters and rollouts: list, detail (members, server picker,
 * configuration items, drift check, reconcile, starting a rollout with plan
 * preview and step-up) and the rollout detail with live batches, pause and
 * abort.
 *
 * The tests open `/clusters`, `/clusters/:id` and `/rollouts/:id`.
 */
async function setup(
  page: Page,
  wrap: (h: Record<string, ConnectHandler>) => Record<string, ConnectHandler> = (h) => h,
): Promise<ClustersCalls> {
  const calls = newCalls();
  await mockConnect(page, wrap(clustersHandlers(calls)));
  await login(page);
  return calls;
}

/** An element only the real page renders (not the "coming soon" placeholder). */
const MARKER: Record<string, string> = {
  '/clusters': 'cluster-row',
  '/clusters/c1': 'cluster-metrics',
  '/rollouts/ro-1': 'rollout-status',
};

async function open(page: Page, path: string): Promise<void> {
  await page.goto(path);
  await expect(page).toHaveURL(new RegExp(`${path}$`));
  await expect(page.getByTestId(MARKER[path]).first()).toBeVisible();
}

test('lists clusters with health and opens the detail', async ({ page }) => {
  await setup(page);
  await open(page, '/clusters');
  await expect(page.getByRole('heading', { level: 1, name: 'Cluster' })).toBeVisible();
  const row = page.getByTestId('cluster-row');
  await expect(row).toHaveCount(1);
  await expect(row).toContainText('web');
  await expect(row).toContainText('2 von 2');
  await expect(row).toContainText('Beeinträchtigt');
  await row.getByRole('link', { name: 'web' }).click();
  await expect(page).toHaveURL(/\/clusters\/c1$/);
  await expect(page.getByRole('heading', { level: 1, name: 'web' })).toBeVisible();
});

test('adds a member through the server picker with label filter', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/clusters/c1');
  await expect(page.getByTestId('member-row')).toHaveCount(2);

  await page.getByRole('button', { name: 'Server hinzufügen' }).click();
  const dialog = page.getByRole('dialog', { name: 'Server hinzufügen' });
  await dialog.getByLabel('Labels filtern').fill('env=prod');
  await expect(dialog.getByTestId('candidate')).toHaveCount(1);
  await expect(dialog.getByTestId('candidate')).toContainText('web-03');
  await dialog.getByTestId('candidate').getByRole('checkbox').check();
  await dialog.getByLabel('Rollen für die neuen Mitglieder').fill('web');
  await dialog.getByRole('button', { name: '1 Server hinzufügen' }).click();
  await expect(dialog).toBeHidden();

  expect(calls.add).toEqual([
    { clusterId: 'c1', members: [{ serverId: 'srv-3', roles: ['web'] }] },
  ]);
  await expect(page.getByTestId('member-row')).toHaveCount(3);
});

test('adds a sysctl item', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/clusters/c1');
  await page.getByRole('tab', { name: 'Konfiguration' }).click();
  await expect(page.getByTestId('item-row')).toHaveCount(1);

  await page.getByRole('button', { name: 'Element hinzufügen' }).click();
  const dialog = page.getByRole('dialog', { name: 'Konfigurationselement hinzufügen' });
  await dialog.locator('#item-name').fill('netz');
  await expect(dialog.getByTestId('sysctl-editor')).toBeVisible();
  await dialog.locator('#sysctl-key-0').fill('net.ipv4.ip_forward');
  await dialog.locator('#sysctl-value-0').fill('1');
  await dialog.getByRole('button', { name: 'Element speichern' }).click();
  await expect(dialog).toBeHidden();

  expect(calls.putItem).toHaveLength(1);
  expect(calls.putItem[0]).toMatchObject({ clusterId: 'c1', name: 'netz', kind: 'sysctl' });
  expect(JSON.parse(calls.putItem[0]['specJson'] as string)).toEqual({
    values: { 'net.ipv4.ip_forward': '1' },
  });
  await expect(page.getByTestId('item-row')).toHaveCount(2);
});

test('checks drift, reconciles and follows the rollout live', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/clusters/c1');
  await page.getByRole('tab', { name: 'Drift' }).click();

  await page.getByTestId('drift-check').click();
  await expect.poll(() => calls.checkDrift).toEqual(['c1']);
  const rows = page.getByTestId('drift-row');
  await expect(rows).toHaveCount(2);
  await expect(rows.first()).toContainText('web-02');
  await expect(rows.first()).toContainText('Abweichung');
  await expect(rows.first()).toContainText('values.vm.swappiness');
  await expect(page.getByTestId('drift-summary')).toContainText('1 synchron, 1 abweichend');

  await page.getByTestId('drift-reconcile').click();
  const dialog = page.getByRole('dialog', { name: 'web angleichen' });
  await dialog.getByLabel('Server pro Batch').fill('1');
  await dialog.getByRole('button', { name: 'Angleichen starten' }).click();
  await expect(dialog).toBeHidden();
  await expect.poll(() => calls.reconcile.length).toBe(1);
  expect(calls.reconcile[0]).toMatchObject({ clusterId: 'c1', strategy: { batchSize: 1 } });

  // The rollout page streams the run until it is finished.
  await expect(page).toHaveURL(/\/rollouts\/ro-1$/);
  await expect(page.getByTestId('rollout-batch')).toHaveCount(2);
  await expect(page.getByTestId('rollout-status')).toHaveText('Erfolgreich');
  await expect(page.getByTestId('rollout-live')).toContainText('Abgeschlossen');
  await expect(page.getByTestId('rollout-step')).toHaveCount(2);
});

test('pauses and aborts a running rollout after confirmation', async ({ page }) => {
  const calls = await setup(page, holdRollout);
  await open(page, '/rollouts/ro-1');
  await expect(page.getByTestId('rollout-status')).toHaveText('Läuft');
  const steps = page.getByTestId('rollout-step');
  await expect(steps.first()).toContainText('web-01');
  await expect(steps.first()).toContainText('Erfolgreich');

  await page.getByRole('button', { name: 'Pausieren' }).click();
  await page
    .getByRole('dialog', { name: 'Rollout pausieren?' })
    .getByRole('button', { name: 'Pausieren' })
    .click();
  await expect.poll(() => calls.pause).toEqual(['ro-1']);
  await expect(page.getByTestId('rollout-status')).toHaveText('Pausiert');

  await page.getByRole('button', { name: 'Rollout abbrechen' }).click();
  const confirm = page.getByRole('dialog', { name: 'Rollout „web angleichen“ abbrechen?' });
  await confirm.getByRole('button', { name: 'Rollout abbrechen' }).click();
  await expect.poll(() => calls.abort).toEqual(['ro-1']);
  await expect(page.getByTestId('rollout-status')).toHaveText('Abgebrochen');
});

test('previews and starts a reboot rollout with a fresh TOTP code', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/clusters/c1');
  await page.getByRole('tab', { name: 'Rollouts' }).click();

  await page.getByTestId('start-rollout').click();
  const dialog = page.getByRole('dialog', { name: 'Rollout für web starten' });
  await dialog.getByLabel('Name (optional)').fill('Kernel-Neustart');
  await dialog.getByText('Server neu starten', { exact: true }).click();
  await dialog.getByLabel('Verzögerung (Sekunden)').fill('30');
  await dialog.getByText('web', { exact: true }).click();
  await dialog.getByLabel('Server pro Batch').fill('1');

  await dialog.getByRole('button', { name: 'Plan anzeigen' }).click();
  await expect(dialog.getByTestId('start-rollout-plan-summary')).toHaveText(
    '1 Server in 1 Batch, 1 übersprungen',
  );
  await expect(dialog.getByTestId('start-rollout-plan-batch')).toHaveText('Batch 1: web-01');
  await expect(dialog.getByTestId('start-rollout-plan-skipped')).toContainText(
    'server is in maintenance',
  );
  expect(calls.start).toHaveLength(1);
  expect(calls.start[0]).toMatchObject({
    name: 'Kernel-Neustart',
    dryRun: true,
    target: { cluster: { clusterId: 'c1', roles: ['web'] } },
    action: { reboot: { delaySeconds: 30 } },
    strategy: { batchSize: 1 },
  });

  await dialog.getByRole('button', { name: 'Starten', exact: true }).click();
  const totp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await totp.getByLabel('Einmalcode').fill('654321');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toBeHidden();
  await expect(dialog).toBeHidden();

  // The rejected and the repeated start carry the request of the preview without dry run.
  expect(calls.start).toHaveLength(3);
  expect(calls.totp).toBe(1);
  const planned = { ...calls.start[0] };
  delete planned['dryRun'];
  for (const real of calls.start.slice(1)) {
    expect(real['dryRun']).toBeUndefined();
    expect(real).toEqual(planned);
  }

  await expect(page).toHaveURL(/\/rollouts\/ro-2$/);
  await expect(page.getByTestId('rollout-batch')).toHaveCount(2);
  await expect(page.getByTestId('rollout-status')).toHaveText('Erfolgreich');
});
