import { expect, test, type Page } from '@playwright/test';
import { login } from './clusters-mock';
import { mockConnect } from './connect-mock';
import {
  KUBECONFIG,
  READER,
  kubernetesHandlers,
  newKubernetesCalls,
  type KubernetesCalls,
  type KubernetesMockOptions,
} from './kubernetes-mock';

/**
 * Kubernetes clusters: list, import wizard with polling until the cluster
 * agent connects, detail with nodes and server links, kubeconfig download
 * with the token shown once, token revocation, RBAC bindings (admin and
 * read-only) and removing a cluster with name confirmation and a fresh
 * second factor.
 *
 * The tests open `/kubernetes` and `/kubernetes/:id` (routes of
 * `features/kubernetes/kubernetes.routes.ts`).
 */
async function setup(page: Page, opts: KubernetesMockOptions = {}): Promise<KubernetesCalls> {
  const calls = newKubernetesCalls();
  await mockConnect(page, kubernetesHandlers(calls, opts));
  await login(page);
  return calls;
}

/** An element only the real page renders (not the "coming soon" placeholder). */
async function open(page: Page, path: string, marker: string): Promise<void> {
  await page.goto(path);
  await expect(page).toHaveURL(new RegExp(`${path}$`));
  await expect(page.getByTestId(marker).first()).toBeVisible();
}

test('lists clusters and opens the detail with nodes', async ({ page }) => {
  await setup(page);
  await open(page, '/kubernetes', 'k8s-cluster-row');
  await expect(page.getByRole('heading', { level: 1, name: 'Kubernetes' })).toBeVisible();
  const row = page.getByTestId('k8s-cluster-row');
  await expect(row).toHaveCount(1);
  await expect(row).toContainText('prod');
  await expect(row).toContainText('Importiert');
  await expect(row).toContainText('k3s');
  await expect(row).toContainText('v1.31.2+k3s1');
  await expect(row).toContainText('Vollzugriff');
  await expect(row).toContainText('Online');
  await expect(row).toContainText('3 von 3');
  await expect(row).toContainText('Verbunden');

  await row.getByRole('link', { name: 'prod' }).click();
  await expect(page).toHaveURL(/\/kubernetes\/k1$/);
  await expect(page.getByRole('heading', { level: 1, name: 'prod' })).toBeVisible();
  await expect(page.getByTestId('k8s-metrics')).toContainText('Erreichbar');
  const nodes = page.getByTestId('k8s-node-row');
  await expect(nodes).toHaveCount(3);
  await expect(nodes.first().getByRole('link', { name: 'node-01' })).toHaveAttribute(
    'href',
    '/servers/srv-1',
  );
  await expect(nodes.nth(1)).toContainText('Vorschlag: node-02 (Machine-ID)');
});

test('links a suggested node to its server', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/kubernetes/k1', 'k8s-metrics');
  await page.getByRole('button', { name: 'node-02 mit node-02 verknüpfen' }).click();
  await expect(
    page.getByTestId('k8s-node-row').nth(1).getByRole('link', { name: 'node-02' }),
  ).toBeVisible();
  expect(calls.links).toEqual([
    { clusterId: 'k1', serverId: 'srv-2', nodeName: 'node-02', role: 'worker' },
  ]);
});

test('imports a cluster and waits until the agent connects', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/kubernetes', 'k8s-cluster-row');
  await page.getByRole('button', { name: 'Cluster importieren' }).click();
  const dialog = page.getByRole('dialog', { name: 'Cluster importieren' });

  await dialog.getByRole('textbox', { name: 'Name' }).fill('Edge');
  await dialog.getByRole('button', { name: 'Manifest erzeugen' }).click();
  await expect(dialog).toContainText('Nur Kleinbuchstaben');
  expect(calls.imports).toEqual([]);

  await dialog.getByRole('textbox', { name: 'Name' }).fill('edge');
  await expect(dialog.getByText('cluster-admin-Rechte')).toBeVisible();
  await dialog.getByText('Nur lesen', { exact: true }).click();
  await dialog.getByRole('button', { name: 'Manifest erzeugen' }).click();

  await expect(dialog.getByLabel('Befehl für den Ziel-Cluster')).toHaveValue(
    'kubectl apply -f https://deck.example.org/import/zdi_e2e.yaml',
  );
  expect(calls.imports).toEqual([{ name: 'edge', mode: 'K8S_AGENT_MODE_READONLY' }]);

  await expect(dialog.getByTestId('import-connected')).toContainText('edge ist verbunden.', {
    timeout: 15_000,
  });
  await expect(dialog.getByTestId('import-connected')).toContainText(
    'Kubernetes v1.30.5+rke2r1, 2 Nodes.',
  );
  await dialog.getByRole('link', { name: 'Cluster öffnen' }).click();
  await expect(page).toHaveURL(/\/kubernetes\/k2$/);
  await expect(page.getByRole('heading', { level: 1, name: 'edge' })).toBeVisible();
});

test('downloads a kubeconfig, shows the token once and revokes it', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write']);
  const calls = await setup(page);
  await open(page, '/kubernetes/k1', 'k8s-metrics');
  await page.getByRole('button', { name: 'kubeconfig herunterladen' }).click();
  const dialog = page.getByRole('dialog', { name: 'kubeconfig für prod' });
  await dialog.getByLabel('Bezeichnung (optional)').fill('Laptop 2');
  await dialog.getByLabel('Gültigkeit').selectOption({ label: '1 Tag' });
  await dialog.getByRole('button', { name: 'Erzeugen' }).click();

  await expect(dialog.getByLabel('Token', { exact: true })).toHaveValue('zdk_e2eSecretToken');
  await expect(dialog.getByLabel('kubeconfig', { exact: true })).toHaveValue(KUBECONFIG);
  expect(calls.kubeconfigs).toEqual([{ clusterId: 'k1', ttlSeconds: 86400, name: 'Laptop 2' }]);

  const downloadPromise = page.waitForEvent('download');
  await dialog.getByRole('button', { name: 'Datei herunterladen' }).click();
  const download = await downloadPromise;
  expect(download.suggestedFilename()).toBe('prod-kubeconfig.yaml');

  await dialog.getByRole('button', { name: 'Token kopieren' }).click();
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe('zdk_e2eSecretToken');

  await dialog.getByRole('button', { name: 'Fertig' }).click();
  await expect(dialog).toBeHidden();

  await page.getByRole('tab', { name: 'Zugang' }).click();
  const tokens = page.getByTestId('token-row');
  await expect(tokens).toHaveCount(2);
  await page.getByRole('button', { name: 'Token Laptop 2 widerrufen' }).click();
  const confirm = page.getByRole('dialog', { name: 'Token Laptop 2 widerrufen?' });
  await confirm.getByRole('button', { name: 'Token widerrufen' }).click();
  await expect(tokens).toHaveCount(1);
  expect(calls.revoked).toEqual(['t2']);
});

test('admins add and remove RBAC bindings', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/kubernetes/k1', 'k8s-metrics');
  await page.getByRole('tab', { name: 'RBAC' }).click();
  await expect(page.getByTestId('binding-row')).toHaveCount(3);

  await page.getByRole('button', { name: 'Bindung hinzufügen' }).click();
  const dialog = page.getByRole('dialog', { name: 'Bindung hinzufügen' });
  await dialog.getByText('Einzelner Benutzer', { exact: true }).click();
  await dialog.getByLabel('Benutzername').fill('bob');
  await dialog.getByLabel('Namespace (optional)').fill('web');
  await dialog.getByLabel('ClusterRole').fill('edit');
  await dialog.getByRole('button', { name: 'Bindung anlegen' }).click();
  await expect(dialog).toBeHidden();
  expect(calls.bindings).toEqual([
    { clusterId: 'k1', namespace: 'web', subjectKind: 'user', subject: 'bob', clusterRole: 'edit' },
  ]);
  await expect(page.getByTestId('binding-row')).toHaveCount(4);
  await expect(page.getByRole('table').filter({ hasText: 'Namespace web' })).toContainText(
    'zenitdeck:user:bob',
  );

  await page.getByRole('button', { name: 'Bindung Benutzer bob → edit entfernen' }).click();
  await page
    .getByRole('dialog', { name: 'Bindung Benutzer bob → edit entfernen?' })
    .getByRole('button', { name: 'Bindung entfernen' })
    .click();
  await expect(page.getByTestId('binding-row')).toHaveCount(3);
  expect(calls.deletedBindings).toEqual(['b4']);
});

test('read-only users see no write actions', async ({ page }) => {
  await setup(page, { user: READER });
  await open(page, '/kubernetes', 'k8s-cluster-row');
  await expect(page.getByRole('button', { name: 'Cluster importieren' })).toHaveCount(0);
  await page.goto('/kubernetes/k1');
  await expect(page.getByTestId('k8s-metrics')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Weitere Aktionen' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: /verknüpfen$/ })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'kubeconfig herunterladen' })).toBeVisible();
  await page.getByRole('tab', { name: 'RBAC' }).click();
  await expect(page.getByTestId('binding-row')).toHaveCount(3);
  await expect(page.getByRole('button', { name: 'Bindung hinzufügen' })).toHaveCount(0);
  await expect(page.getByText('Bindungen kann nur ein Admin ändern.')).toBeVisible();
});

test('removes a cluster with name confirmation and a fresh second factor', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/kubernetes/k1', 'k8s-metrics');
  await page.getByRole('button', { name: 'Weitere Aktionen' }).click();
  await page.getByRole('menuitem', { name: 'Cluster entfernen' }).click();

  const confirm = page.getByRole('dialog', { name: 'Cluster prod aus ZenitDeck entfernen?' });
  const button = confirm.getByRole('button', { name: 'Endgültig entfernen' });
  await expect(button).toBeDisabled();
  await confirm.getByRole('textbox').fill('prod');
  await button.click();

  const stepUp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await stepUp.getByLabel('Einmalcode').fill('123456');
  await stepUp.getByRole('button', { name: 'Bestätigen' }).click();

  const cleanup = page.getByRole('dialog', { name: 'Cluster-Agent im Cluster entfernen' });
  await expect(cleanup.getByLabel('Befehl zum Entfernen')).toHaveValue(
    'kubectl delete namespace zenitdeck-system',
  );
  expect(calls.verifyTotp).toBe(1);
  expect(calls.deletes).toEqual([{ id: 'k1', confirmName: 'prod' }]);
  await cleanup.getByRole('button', { name: 'Fertig' }).click();
  await expect(page).toHaveURL(/\/kubernetes$/);
  await expect(page.getByText('Noch kein Kubernetes-Cluster')).toBeVisible();
});
