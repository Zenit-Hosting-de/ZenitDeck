import { expect, test, type Page } from '@playwright/test';
import { login } from './clusters-mock';
import { mockConnect } from './connect-mock';
import { k8sNodeHandlers, newNodeCalls, type NodeCalls } from './k8s-nodes-mock';

/**
 * Kubernetes node management and monitoring: tab "Nodes" of the cluster
 * detail (table, node detail, cordon/uncordon, drain with name confirmation
 * and job progress, labels), tab "Monitoring" (health summary, problems
 * with links, charts) and the node page `/kubernetes/:id/nodes/:node`.
 *
 * The tabs are `K8sNodesTab` / `K8sMonitoringTab` embedded into the cluster
 * detail (`features/kubernetes/k8s-cluster-detail.html`) and the route of
 * `features/k8s-nodes/k8s-nodes.routes.ts`.
 */
async function setup(page: Page): Promise<NodeCalls> {
  const calls = newNodeCalls();
  await mockConnect(page, k8sNodeHandlers(calls));
  await login(page);
  return calls;
}

async function openTab(page: Page, name: 'Nodes' | 'Monitoring'): Promise<void> {
  await page.goto('/kubernetes/k1');
  await page.getByRole('tab', { name, exact: true }).click();
}

test('lists the nodes with usage, server link and state', async ({ page }) => {
  await setup(page);
  await openTab(page, 'Nodes');
  const rows = page.getByTestId('k8s-node-item');
  await expect(rows).toHaveCount(3);
  // The not ready node comes first.
  await expect(rows.first()).toContainText('node-03');
  await expect(rows.first()).toContainText('Nicht bereit');
  const linked = rows.filter({ hasText: 'node-01' }).first();
  await expect(linked.getByRole('link', { name: 'node-01' })).toHaveAttribute(
    'href',
    '/servers/srv-1',
  );
  await expect(linked.getByRole('meter', { name: 'CPU-Auslastung von node-01' })).toHaveAttribute(
    'aria-valuenow',
    '25',
  );

  await page.getByRole('searchbox', { name: 'Nodes filtern' }).fill('node-02');
  await expect(rows).toHaveCount(1);
});

test('cordons and uncordons a node', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page, 'Nodes');
  await page.getByRole('button', { name: 'Weitere Aktionen für node-02' }).click();
  await page.getByRole('menuitem', { name: 'Sperren (cordon)' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Sperren' }).click();
  await expect(page.getByText('node-02 ist gesperrt.')).toBeVisible();
  expect(calls.cordon).toEqual(['node-02']);
  const row = page.getByTestId('k8s-node-item').filter({ hasText: 'node-02' });
  await expect(row.getByTestId('k8s-node-cordoned')).toBeVisible();

  await page.getByRole('button', { name: 'Weitere Aktionen für node-02' }).click();
  await page.getByRole('menuitem', { name: 'Freigeben (uncordon)' }).click();
  await expect(page.getByText('node-02 ist wieder planbar.')).toBeVisible();
  expect(calls.uncordon).toEqual(['node-02']);
});

test('opens the node detail and drains it with name confirmation', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page, 'Nodes');
  await page.getByRole('button', { name: 'Details zu node-01' }).click();
  await expect(page.getByTestId('k8s-node-detail-status')).toHaveText('Bereit');
  await expect(page.getByTestId('k8s-node-condition').first()).toContainText('Ready');
  await expect(page.getByTestId('k8s-node-labels')).toContainText('env=prod');
  await expect(page.getByTestId('k8s-node-pod')).toHaveCount(2);
  await expect(page.getByTestId('k8s-node-pod').filter({ hasText: 'api-7f9c' })).toContainText(
    'CrashLoopBackOff',
  );

  await page.getByRole('button', { name: 'Leeren (drain)' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByTestId('drain-impact')).toContainText('2 Pods');
  const start = dialog.getByRole('button', { name: 'Node leeren' });
  await expect(start).toBeDisabled();
  await dialog.getByLabel('Lokale Daten (emptyDir) löschen').check();
  await dialog.getByLabel('Zeitlimit (Sekunden)').fill('300');
  await dialog.getByLabel('Zur Bestätigung den Node-Namen eingeben').fill('node-01');
  await start.click();
  await expect(dialog.getByTestId('job-progress')).toBeVisible();
  await expect(dialog.getByTestId('job-state')).toHaveText('Erfolgreich');
  expect(calls.drain).toEqual([
    expect.objectContaining({
      clusterId: 'k1',
      name: 'node-01',
      confirmName: 'node-01',
      deleteEmptydirData: true,
      timeoutSeconds: 300,
    }),
  ]);
  await dialog.getByRole('button', { name: 'Schließen' }).last().click();
  await expect(dialog).toHaveCount(0);

  await page.getByRole('button', { name: 'Zurück zur Liste' }).click();
  await expect(page.getByTestId('k8s-node-item')).toHaveCount(3);
});

test('edits the labels of a node', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page, 'Nodes');
  await page.getByRole('button', { name: 'Details zu node-01' }).click();
  await page.getByRole('button', { name: 'Labels bearbeiten' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByTestId('protected-labels')).toContainText('kubernetes.io/hostname');
  await dialog.getByRole('button', { name: 'Label hinzufügen' }).click();
  await dialog.getByRole('textbox', { name: 'Schlüssel' }).last().fill('team');
  await dialog.getByRole('textbox', { name: 'Wert' }).last().fill('platform');
  await dialog.getByRole('button', { name: 'Labels speichern' }).click();
  await expect(dialog).toHaveCount(0);
  expect(calls.labels).toEqual([
    expect.objectContaining({ name: 'node-01', set: { team: 'platform' } }),
  ]);
  await expect(page.getByTestId('k8s-node-labels')).toContainText('team=platform');
});

test('shows health, problems and charts in the monitoring tab', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page, 'Monitoring');
  await expect(page.getByTestId('k8s-mon-state')).toHaveText('Kritisch');
  await expect(page.getByTestId('k8s-mon-metrics')).toContainText('2 von 3');
  await expect(page.getByTestId('k8s-mon-metrics')).toContainText('36 von 40');
  const problems = page.getByTestId('k8s-problem');
  await expect(problems).toHaveCount(3);
  await expect(problems.first()).toContainText('Node nicht bereit');
  await expect(problems.first().getByRole('link', { name: 'node-03 öffnen' })).toHaveAttribute(
    'href',
    '/kubernetes/k1/nodes/node-03',
  );
  await page.getByLabel('Art').selectOption('pvc_pending');
  await expect(problems).toHaveCount(1);
  await expect(page.getByTestId('k8s-certificate')).toContainText('20 Tage');
  await expect(page.getByTestId('k8s-mon-charts').getByRole('img')).toHaveCount(4);
  expect(calls.watchHealth).toBeGreaterThan(0);
  expect(calls.queries[0]).toMatchObject({ clusterId: 'k1', scope: 'K8S_METRIC_SCOPE_CLUSTER' });
});

test('opens the node page by its address', async ({ page }) => {
  await setup(page);
  const path = '/kubernetes/k1/nodes/node-03';
  await page.goto(path);
  await expect(page.getByRole('heading', { level: 1, name: 'node-03' })).toBeVisible();
  await expect(page.getByTestId('k8s-node-detail-status')).toHaveText('Nicht bereit');
});
