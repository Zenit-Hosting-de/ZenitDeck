import { expect, test, type Page } from '@playwright/test';
import {
  CLUSTER_NAMES,
  newPluginCalls,
  pluginHandlers,
  type PluginCalls,
  type PluginType,
} from './cluster-plugins-mock';
import { login } from './clusters-mock';
import { mockConnect } from './connect-mock';

/**
 * Cluster plugin status (features/cluster-plugins) inside the logical
 * cluster detail `/clusters/:id`: Proxmox nodes and quorum, Ceph health and
 * OSD out/in/purge (typed name, fresh second factor through StepUp), keepalived VIPs, Patroni switchover
 * and Redis Sentinel failover.
 *
 * `ClusterPluginStatus` is the tab "Plugin-Status" of
 * features/clusters/cluster-detail.html (see docs/cluster-plugins.md).
 */
async function setup(page: Page, type: PluginType, role?: string): Promise<PluginCalls> {
  const calls = newPluginCalls();
  await mockConnect(page, pluginHandlers(calls, type, role));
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
