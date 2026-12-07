import { expect, test, type Page } from '@playwright/test';
import { login } from './clusters-mock';
import { mockConnect } from './connect-mock';
import { helmHandlers, newHelmCalls, type HelmCalls } from './helm-mock';
import { READER } from './kubernetes-mock';

/**
 * Helm: repositories (admin), chart catalog and detail, install wizard with
 * dry-run preview and job progress (routes of features/helm/helm.routes.ts),
 * and tab "Helm" of the cluster detail (releases, release detail, rollback,
 * uninstall with name confirmation).
 */
async function setup(page: Page, user?: typeof READER): Promise<HelmCalls> {
  const calls = newHelmCalls();
  await mockConnect(page, helmHandlers(calls, user ? { user } : {}));
  await login(page);
  return calls;
}

async function openPage(page: Page, path: string): Promise<void> {
  await page.goto(path);
  await expect.poll(() => new URL(page.url()).pathname).toMatch(/^\/helm/);
}

async function openTab(page: Page): Promise<void> {
  await page.goto('/kubernetes/k1');
  await page.getByRole('tab', { name: 'Helm', exact: true }).click();
}

test('admins add and delete repositories', async ({ page }) => {
  const calls = await setup(page);
  await openPage(page, '/helm/repositories');
  await expect(page.getByTestId('helm-repo-row')).toHaveCount(1);
  await expect(page.getByTestId('helm-repo-row')).toContainText('bitnami');

  await page.getByRole('button', { name: 'Repository hinzufügen' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Name', { exact: true }).fill('jetstack');
  await dialog.getByLabel('Adresse').fill('http://charts.jetstack.io');
  await dialog.getByRole('button', { name: 'Hinzufügen' }).click();
  // http:// is switched off in the mocked panel configuration.
  await expect(
    dialog.getByText('Unverschlüsseltes http:// ist im Panel abgeschaltet.', { exact: false }),
  ).toBeVisible();
  expect(calls.added).toHaveLength(0);
  await dialog.getByLabel('Adresse').fill('https://charts.jetstack.io');
  await dialog.getByRole('button', { name: 'Hinzufügen' }).click();
  await expect(page.getByTestId('helm-repo-row')).toHaveCount(2);
  expect(calls.added).toEqual([
    expect.objectContaining({ name: 'jetstack', url: 'https://charts.jetstack.io' }),
  ]);

  await page.getByRole('button', { name: 'Weitere Aktionen für jetstack' }).click();
  await page.getByRole('menuitem', { name: 'Löschen' }).click();
  const confirm = page.getByRole('dialog');
  await confirm.getByLabel('Zum Bestätigen „jetstack“ eingeben').fill('jetstack');
  await confirm.getByRole('button', { name: 'Löschen' }).click();
  await expect(page.getByTestId('helm-repo-row')).toHaveCount(1);
  expect(calls.deleted).toEqual([expect.objectContaining({ confirmName: 'jetstack' })]);
});

test('readers see repositories without actions', async ({ page }) => {
  await setup(page, READER);
  await openPage(page, '/helm/repositories');
  await expect(page.getByTestId('helm-repo-row')).toHaveCount(1);
  await expect(page.getByRole('button', { name: 'Repository hinzufügen' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Weitere Aktionen für bitnami' })).toHaveCount(0);
});

test('searches the catalog and opens a chart', async ({ page }) => {
  const calls = await setup(page);
  await openPage(page, '/helm/charts?cluster=k1');
  await expect(page.getByTestId('helm-chart-row')).toHaveCount(2);
  await page.getByRole('searchbox', { name: 'Charts durchsuchen' }).fill('postgres');
  await expect(page.getByTestId('helm-chart-row')).toHaveCount(1);
  expect(calls.searches.some((s) => s['query'] === 'postgres')).toBe(true);

  await page.getByRole('searchbox', { name: 'Charts durchsuchen' }).fill('nginx');
  await page.getByRole('link', { name: 'Details zu nginx' }).click();
  await expect(page.getByText('This chart bootstraps an NGINX deployment.')).toBeVisible();
  await page.getByRole('tab', { name: 'Standardwerte' }).click();
  await expect(page.getByText('replicaCount: 1')).toBeVisible();
  await expect(page.getByTestId('helm-install-link')).toHaveAttribute('href', /\/helm\/install\?/);
});

test('installs a chart after the dry-run preview', async ({ page }) => {
  const calls = await setup(page);
  await openPage(page, '/helm/install?repositoryId=r1&chart=nginx&version=15.0.0&cluster=k1');
  await expect(page.getByLabel('Release-Name')).toHaveValue('nginx');
  await page.getByLabel('Namespace', { exact: true }).fill('web');
  await page.getByRole('button', { name: 'Weiter' }).click();

  await page.getByLabel('Eigene Werte (values.yaml)').fill('replicaCount: 2\n');
  await page.getByRole('button', { name: 'Vorschau berechnen' }).click();
  await expect(page.getByTestId('helm-plan-summary')).toContainText('2 neu');
  await expect(page.getByTestId('helm-plan-change')).toHaveCount(2);
  expect(calls.plans).toEqual([
    expect.objectContaining({
      clusterId: 'k1',
      namespace: 'web',
      releaseName: 'nginx',
      valuesYaml: 'replicaCount: 2\n',
    }),
  ]);
  await page.getByRole('button', { name: 'Weiter' }).click();

  await expect(page.getByTestId('helm-install-summary')).toContainText(
    'nginx wird im Namespace web',
  );
  await page.getByRole('button', { name: 'Installation starten' }).click();
  await expect(page.getByText('erfolgreich abgeschlossen')).toBeVisible();
  expect(calls.installs).toEqual([expect.objectContaining({ planDigest: 'sha256:plan-1' })]);
});

test('lists the releases of a cluster, failed first', async ({ page }) => {
  await setup(page);
  await openTab(page);
  const rows = page.getByTestId('helm-release-row');
  await expect(rows).toHaveCount(2);
  await expect(rows.first()).toContainText('db');
  await expect(rows.first()).toContainText('Fehlgeschlagen');
  await expect(page.getByTestId('helm-install-chart')).toHaveAttribute(
    'href',
    '/helm/charts?cluster=k1',
  );
});

test('rolls back and uninstalls a release', async ({ page }) => {
  const calls = await setup(page);
  await openTab(page);
  await page.getByRole('button', { name: 'Details zu web' }).click();
  await expect(page.getByTestId('helm-release-status')).toHaveText('Bereitgestellt');
  await expect(
    page.getByText('NGINX can be accessed through the service web-nginx.'),
  ).toBeVisible();
  await page.getByRole('tab', { name: 'Werte' }).click();
  await expect(page.getByTestId('helm-values-keys')).toContainText('replicaCount');
  expect(calls.valuesRequested).toBe(0);

  await page.getByRole('tab', { name: 'Verlauf' }).click();
  await expect(page.getByTestId('helm-history-row')).toHaveCount(3);
  await page.getByRole('button', { name: 'Auf Revision 2 zurücksetzen' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Zurücksetzen' }).click();
  await expect(page.getByText('erfolgreich abgeschlossen')).toBeVisible();
  expect(calls.rollbacks).toEqual([expect.objectContaining({ name: 'web', revision: 2 })]);
  await page.keyboard.press('Escape');

  await page.getByRole('button', { name: 'Deinstallieren' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Name des Releases').fill('wbe');
  await expect(dialog.getByText('Der Name stimmt nicht überein.')).toBeVisible();
  await expect(dialog.getByRole('button', { name: 'Deinstallieren' })).toBeDisabled();
  expect(calls.uninstalls).toHaveLength(0);
  await dialog.getByLabel('Name des Releases').fill('web');
  await dialog.getByRole('button', { name: 'Deinstallieren' }).click();
  await expect(page.getByText('web wird deinstalliert.')).toBeVisible();
  expect(calls.uninstalls).toEqual([expect.objectContaining({ name: 'web', confirmName: 'web' })]);
});
