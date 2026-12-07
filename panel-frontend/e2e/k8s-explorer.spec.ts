import { expect, test, type Page } from '@playwright/test';
import { login } from './clusters-mock';
import { mockConnect } from './connect-mock';
import { k8sExplorerHandlers, newExplorerCalls, type ExplorerCalls } from './k8s-explorer-mock';
import { READER } from './kubernetes-mock';

/**
 * Kubernetes resource explorer: tab "Ressourcen" of the cluster detail
 * (type navigator, namespace selector, live table, detail with YAML
 * edit/dry-run/apply, events, pod logs, secret values, scale/restart/delete).
 *
 * The tab is `K8sExplorerTab` (features/k8s-explorer) embedded into the
 * cluster detail (`features/kubernetes/k8s-cluster-detail.html`).
 */
async function setup(page: Page, user?: typeof READER): Promise<ExplorerCalls> {
  const calls = newExplorerCalls();
  await mockConnect(page, k8sExplorerHandlers(calls, user ? { user } : {}));
  await login(page);
  return calls;
}

async function openTab(page: Page): Promise<void> {
  await page.goto('/kubernetes/k1');
  await page.getByRole('tab', { name: 'Ressourcen', exact: true }).click();
}

const navItem = (page: Page, kind: string) =>
  page
    .getByTestId('k8s-nav-item')
    .filter({ hasText: new RegExp(`^\\s*${kind}\\b`) })
    .first();

test('groups the types and lists pods of all namespaces live', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page);
  for (const group of ['Workloads', 'Netzwerk', 'Konfiguration', 'Cluster', 'cert-manager.io']) {
    await expect(page.getByText(group, { exact: true }).first()).toBeVisible();
  }
  await expect(navItem(page, 'Pod')).toHaveAttribute('aria-current', /.+/);
  const rows = page.getByTestId('k8s-resource-row');
  await expect(rows).toHaveCount(2);
  await expect(rows.filter({ hasText: 'worker-0' })).toContainText('jobs');
  await expect(page.getByTestId('k8s-table-mode')).toHaveText(/Live|Verbindet neu/);
  expect(calls.lists.some((l) => l.resource === 'pods' && l.namespace === '')).toBe(true);

  await page.getByRole('searchbox', { name: 'Ressourcentypen filtern' }).fill('deploy');
  await expect(page.getByTestId('k8s-nav-item')).toHaveCount(1);
});

test('filters by label selector', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page);
  await page.getByRole('searchbox', { name: 'Label-Selektor' }).fill('app=web');
  await page.getByRole('button', { name: 'Filtern' }).click();
  await expect.poll(() => calls.lists.some((l) => l.labelSelector === 'app=web')).toBe(true);
});

test('scales and restarts a deployment', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page);
  await navItem(page, 'Deployment').click();
  await expect(page.getByTestId('k8s-resource-row')).toHaveCount(1);

  await page.getByRole('button', { name: 'Weitere Aktionen für web' }).click();
  await page.getByRole('menuitem', { name: 'Skalieren' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Replicas').fill('3');
  await dialog.getByRole('button', { name: 'Skalieren' }).click();
  await expect(page.getByText('web läuft jetzt mit 3 Replicas.')).toBeVisible();
  expect(calls.scales).toEqual([expect.objectContaining({ name: 'web', replicas: 3 })]);

  await page.getByRole('button', { name: 'Weitere Aktionen für web' }).click();
  await page.getByRole('menuitem', { name: 'Neu starten' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Neu starten' }).click();
  await expect(page.getByText('web wird neu gestartet.')).toBeVisible();
  expect(calls.restarts).toHaveLength(1);
});

test('edits YAML with dry-run before applying', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page);
  await navItem(page, 'Deployment').click();
  await page.getByRole('button', { name: 'Details zu web' }).click();
  await expect(page.getByTestId('code-view')).toContainText('name: web');

  const panel = page.locator('app-k8s-yaml-panel');
  await panel.getByRole('button', { name: 'Bearbeiten' }).click();
  const editor = panel.getByLabel('YAML bearbeiten');
  await editor.fill(
    'apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: 4\n',
  );
  await panel.getByRole('button', { name: 'Prüfen (Dry-Run)' }).click();
  await expect(page.getByTestId('yaml-results')).toContainText('Deployment web');
  expect(calls.applies).toEqual([expect.objectContaining({ dryRun: true })]);
  await panel.getByRole('button', { name: 'Anwenden' }).click();
  await expect(page.getByText('web wurde geändert.')).toBeVisible();
  expect(calls.applies).toHaveLength(2);
  expect(calls.applies[1]['dryRun']).toBeFalsy();
});

test('shows pod events and logs', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page);
  await page.getByRole('button', { name: 'Details zu web-7d9f-abc' }).click();
  await page.getByRole('tab', { name: 'Ereignisse' }).click();
  await expect(page.getByTestId('k8s-event-row')).toContainText('BackOff');

  await page.getByRole('tab', { name: 'Logs' }).click();
  await page.getByRole('button', { name: 'Logs anzeigen' }).click();
  await expect(page.getByText('listening on :8080')).toBeVisible();
  await expect(page.getByText('ERROR connection refused')).toBeVisible();
  expect(calls.logs[0]).toEqual(expect.objectContaining({ pod: 'web-7d9f-abc', container: 'app' }));
});

test('reveals a secret value on request', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page);
  await navItem(page, 'Secret').click();
  await page.getByRole('button', { name: 'Details zu db-credentials' }).click();
  await page.getByRole('tab', { name: 'Werte' }).click();
  await expect(page.getByTestId('k8s-secret-masked')).toHaveCount(2);
  await page.getByRole('button', { name: 'Wert von password aufdecken' }).click();
  await expect(page.getByTestId('k8s-secret-value')).toHaveValue('s3cr3t-pw');
  expect(calls.reveals).toEqual([expect.objectContaining({ key: 'password' })]);
  await page.getByRole('button', { name: 'Wert von password verbergen' }).click();
  await expect(page.getByTestId('k8s-secret-masked')).toHaveCount(2);
  await expect(page.getByTestId('k8s-secret-value')).toHaveCount(0);
});

test('deletes a pod after confirmation', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page);
  await page.getByRole('button', { name: 'Weitere Aktionen für worker-0' }).click();
  await page.getByRole('menuitem', { name: 'Löschen' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Löschen' }).click();
  await expect(page.getByText('worker-0 wird gelöscht.')).toBeVisible();
  expect(calls.deletes).toEqual([expect.objectContaining({ name: 'worker-0', namespace: 'jobs' })]);
});

test('readers get no change actions', async ({ page }) => {
  await setup(page, READER);
  await openTab(page);
  await page.getByRole('button', { name: 'Weitere Aktionen für worker-0' }).click();
  await expect(page.getByRole('menuitem', { name: 'Löschen' })).toHaveCount(0);
  await expect(page.getByRole('menuitem', { name: 'Details' })).toBeVisible();
});
