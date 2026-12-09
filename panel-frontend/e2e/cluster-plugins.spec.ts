import { expect, test, type Page } from '@playwright/test';
import {
  CLUSTER_NAMES,
  newPluginCalls,
  pluginHandlers,
  type PluginCalls,
  type PluginOptions,
  type PluginType,
} from './cluster-plugins-mock';
import { login } from './clusters-mock';
import { mockConnect } from './connect-mock';

/**
 * Cluster plugin status (features/cluster-plugins) inside the logical
 * cluster detail `/clusters/:id`: Proxmox nodes and quorum, Ceph health and
 * OSD out/in/purge (typed name, fresh second factor through StepUp), keepalived VIPs, Patroni switchover
 * and Redis Sentinel failover, and the membership plans (join/remove with
 * plan, filter of the joining servers and one-click re-plan when the cluster
 * changed before the plan ran).
 *
 * `ClusterPluginStatus` is the tab "Plugin-Status" of
 * features/clusters/cluster-detail.html (see docs/cluster-plugins.md).
 */
async function setup(page: Page, type: PluginType, role?: string, options?: PluginOptions): Promise<PluginCalls> {
  const calls = newPluginCalls();
  await mockConnect(page, pluginHandlers(calls, type, role, options));
  await login(page);
  return calls;
}

async function open(page: Page): Promise<void> {
  await page.goto('/clusters/c1');
  await page.waitForLoadState('networkidle');
  const tab = page.getByRole('tab', { name: 'Plugin-Status', exact: true });
  await tab.click();
  await expect(page.getByTestId('cluster-plugin-status')).toBeVisible();
}

test('proxmox: nodes and quorum', async ({ page }) => {
  await setup(page, 'proxmox');
  await open(page);
  await expect(page.getByTestId('plugin-state')).toHaveText('Gesund');
  await expect(page.getByTestId('pve-quorum')).toHaveText('Quorum vorhanden');
  await expect(page.getByTestId('pve-node')).toHaveCount(2);
  await expect(page.getByTestId('pve-node').first()).toContainText('10.0.0.1');
});

test('ceph: sets an OSD out and purges it with the typed name', async ({ page }) => {
  const calls = await setup(page, 'ceph');
  await open(page);
  await expect(page.getByTestId('ceph-summary')).toContainText('HEALTH_OK');
  await expect(page.getByTestId('ceph-osd')).toHaveCount(2);

  await page.getByRole('button', { name: 'osd.1 auf out setzen' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Auf out setzen' }).click();
  await expect(page.getByText('osd.1: out done')).toBeVisible();
  expect(calls.osd).toEqual([{ clusterId: 'c1', osdId: 1, op: 'CEPH_OSD_OP_OUT' }]);
  await expect(page.getByTestId('plugin-state')).toHaveText('Beeinträchtigt');
  await expect(page.getByTestId('plugin-reasons')).toContainText('1 of 2 OSDs out');

  await page.getByRole('button', { name: 'osd.1 endgültig entfernen' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('OSD-Name').fill('osd.2');
  await dialog.getByRole('button', { name: 'Endgültig entfernen' }).click();
  await expect(dialog.getByText('Der Name stimmt nicht überein.')).toBeVisible();
  await dialog.getByLabel('OSD-Name').fill('osd.1');
  await dialog.getByRole('button', { name: 'Endgültig entfernen' }).click();
  const totp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await totp.getByLabel('Einmalcode').fill('654321');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toBeHidden();
  await expect(page.getByText('osd.1: purge done')).toBeVisible();
  expect(calls.totp).toBe(1);
  expect(calls.osd.slice(1)).toEqual([
    { clusterId: 'c1', osdId: 1, op: 'CEPH_OSD_OP_PURGE', confirmName: 'osd.1' },
    { clusterId: 'c1', osdId: 1, op: 'CEPH_OSD_OP_PURGE', confirmName: 'osd.1' },
  ]);
  await expect(page.getByTestId('ceph-osd')).toHaveCount(1);
});

test('ceph: an operator can set an OSD out and in but not purge it', async ({ page }) => {
  await setup(page, 'ceph', 'ROLE_OPERATOR');
  await open(page);
  await page.getByRole('button', { name: 'osd.0 auf out setzen' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Auf out setzen' }).click();
  await expect(page.getByRole('button', { name: 'osd.0 auf in setzen' })).toBeVisible();
  await expect(page.getByRole('button', { name: /endgültig entfernen/ })).toHaveCount(0);
});

test('ceph: readonly sees the table without actions', async ({ page }) => {
  await setup(page, 'ceph', 'ROLE_READONLY');
  await open(page);
  await expect(page.getByTestId('ceph-osd')).toHaveCount(2);
  await expect(page.getByRole('button', { name: /auf out setzen/ })).toHaveCount(0);
});

test('keepalived: VIP holder per member', async ({ page }) => {
  await setup(page, 'ha-keepalived');
  await open(page);
  await expect(page.getByTestId('keepalived-vip')).toContainText('web-01');
  await expect(page.getByTestId('keepalived-member').first()).toContainText('10.0.0.100/24');
});

test('patroni: switchover with cluster name', async ({ page }) => {
  const calls = await setup(page, 'ha-patroni');
  await open(page);
  await expect(page.getByTestId('patroni-member').first()).toContainText('pg1');
  await page.getByRole('button', { name: 'Switchover' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Neuer Leader').selectOption('pg2');
  await dialog.getByLabel('Cluster-Name').fill(CLUSTER_NAMES['ha-patroni']);
  await dialog.getByRole('button', { name: 'Wechsel auslösen' }).click();
  await expect(page.getByText('switchover to pg2 scheduled')).toBeVisible();
  expect(calls.switchover).toEqual([{ clusterId: 'c1', candidate: 'pg2', confirmName: 'pg-prod' }]);
});

test('redis: failover with cluster name', async ({ page }) => {
  const calls = await setup(page, 'ha-redis-sentinel');
  await open(page);
  await expect(page.getByTestId('redis-master')).toContainText('10.0.0.21:6379');
  await page.getByRole('button', { name: 'Failover für mymaster' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Cluster-Name').fill('cache');
  await dialog.getByRole('button', { name: 'Failover auslösen' }).click();
  await expect(page.getByText('failover of mymaster started')).toBeVisible();
  expect(calls.failover).toEqual([{ clusterId: 'c1', masterName: 'mymaster', confirmName: 'cache' }]);
});

test('plan: join filters servers by label, plans and runs the job', async ({ page }) => {
  const calls = await setup(page, 'proxmox');
  await open(page);
  await page.getByTestId('plan-join').click();
  const dialog = page.getByRole('dialog', { name: 'Server in pve-prod aufnehmen' });
  // web-01 and web-02 are members; web-03 (env=prod) and db-01 (env=dev) are offered.
  await expect(dialog.getByTestId('plan-candidate')).toHaveCount(2);
  await dialog.getByLabel('Server filtern').fill('env=prod');
  await expect(dialog.getByTestId('plan-candidate')).toHaveCount(1);
  await expect(dialog.getByTestId('plan-filter-count')).toHaveText('1 von 2 Servern angezeigt');
  await dialog.getByRole('checkbox', { name: 'web-03' }).check();
  await dialog.getByLabel('Server filtern').fill('nomatch');
  await expect(dialog.getByTestId('plan-no-match')).toBeVisible();
  await expect(dialog.getByTestId('plan-hidden-selected')).toContainText('1 ausgewählter Server');
  await dialog.getByLabel('Server filtern').fill('');
  await dialog.getByLabel('Rollen').fill('node');
  await dialog.getByRole('button', { name: 'Plan erstellen' }).click();

  await expect(dialog.getByTestId('plan-view')).toBeVisible();
  await expect(dialog.getByTestId('plan-summary')).toHaveText('join 1 member(s)');
  await expect(dialog.getByTestId('plan-step')).toHaveCount(3);
  await expect(dialog.getByTestId('plan-destructive')).toHaveCount(0);
  expect(calls.plans).toEqual([
    { clusterId: 'c1', operation: 'PLUGIN_MEMBER_OPERATION_JOIN', members: [{ serverId: 'srv-3', roles: ['node'] }] },
  ]);

  await dialog.getByRole('button', { name: 'Plan ausführen' }).click();
  await expect(dialog.getByTestId('job-progress')).toBeVisible();
  expect(calls.executions).toEqual([
    { clusterId: 'c1', operation: 'PLUGIN_MEMBER_OPERATION_JOIN', members: [{ serverId: 'srv-3', roles: ['node'] }] },
  ]);
  await dialog.getByRole('button', { name: 'Schließen' }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByText('Die Mitgliedschaft des Clusters wurde geändert.')).toBeVisible();
});

test('plan: a join that now needs the root password is planned again with one click', async ({ page }) => {
  const calls = await setup(page, 'proxmox', undefined, { changeOnExecute: true });
  await open(page);
  await page.getByTestId('plan-join').click();
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('checkbox', { name: 'web-03' }).check();
  await dialog.getByRole('button', { name: 'Plan erstellen' }).click();
  await expect(dialog.getByLabel('Root-Passwort eines bestehenden Proxmox-Nodes')).toHaveCount(0);
  await dialog.getByRole('button', { name: 'Plan ausführen' }).click();

  const stale = dialog.getByTestId('plan-stale');
  await expect(stale).toContainText('Der Plan hat sich seit der Anzeige geändert.');
  await expect(stale).toContainText('Root-Passwort');
  await expect(dialog.getByTestId('plan-error')).toHaveCount(0);
  await expect(dialog.getByRole('button', { name: 'Plan ausführen' })).toBeDisabled();
  await stale.getByRole('button', { name: 'Plan neu erstellen' }).click();
  await expect(stale).toBeHidden();
  await expect(dialog.getByTestId('plan-warnings')).toContainText('the cluster changed');
  expect(calls.plans).toHaveLength(2);
  expect(calls.plans[1]).toEqual(calls.plans[0]);

  await dialog.getByLabel('Root-Passwort eines bestehenden Proxmox-Nodes').fill('s3cret');
  await dialog.getByRole('button', { name: 'Plan ausführen' }).click();
  await expect(dialog.getByTestId('job-progress')).toBeVisible();
  expect(calls.executions).toHaveLength(2);
  expect(calls.executions[1]).toMatchObject({ pveRootPassword: 's3cret' });
});

test('plan: a removal that became destructive needs a new plan, the name and a fresh second factor', async ({
  page,
}) => {
  const calls = await setup(page, 'proxmox', undefined, { changeOnExecute: true });
  await open(page);
  await page.getByTestId('plan-remove').click();
  const dialog = page.getByRole('dialog', { name: 'Mitglieder aus pve-prod entfernen' });
  await expect(dialog.getByLabel('Server filtern')).toHaveCount(0);
  await dialog.getByRole('checkbox', { name: 'web-02' }).check();
  await dialog.getByRole('button', { name: 'Plan erstellen' }).click();
  await expect(dialog.getByTestId('plan-destructive')).toHaveCount(0);
  await dialog.getByRole('button', { name: 'Plan ausführen' }).click();

  const stale = dialog.getByTestId('plan-stale');
  await expect(stale).toContainText('jetzt destruktiv');
  await expect(dialog.getByRole('button', { name: 'Plan ausführen' })).toBeDisabled();
  await stale.getByRole('button', { name: 'Plan neu erstellen' }).click();
  await expect(dialog.getByTestId('plan-destructive')).toBeVisible();

  await dialog.getByLabel('Cluster-Name').fill(CLUSTER_NAMES.proxmox);
  await dialog.getByRole('button', { name: 'Plan ausführen' }).click();
  const totp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await totp.getByLabel('Einmalcode').fill('654321');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toBeHidden();
  await expect(dialog.getByTestId('job-progress')).toBeVisible();
  expect(calls.totp).toBe(1);
  expect(calls.executions.map((e) => e['confirmName'])).toEqual([undefined, 'pve-prod', 'pve-prod']);
});
