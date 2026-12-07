import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import {
  login,
  newCalls,
  provisioningHandlers,
  type ProvisioningCalls,
  type ProvisioningMockOptions,
} from './k8s-provisioning-mock';

/**
 * Kubernetes provisioning: the wizard "Cluster aufsetzen" (distribution and
 * version, servers and roles, configuration from the JSON schema, preflight
 * per server, plan preview, confirmation and live progress).
 *
 * The tests open `/kubernetes/new` (ProvisionWizard).
 */
async function setup(
  page: Page,
  options: ProvisioningMockOptions = {},
): Promise<ProvisioningCalls> {
  const calls = newCalls();
  await mockConnect(page, provisioningHandlers(calls, options));
  await login(page);
  return calls;
}

async function open(page: Page): Promise<void> {
  const path = '/kubernetes/new';
  await page.goto(path);
  await expect(page.getByRole('heading', { level: 1, name: 'Cluster aufsetzen' })).toBeVisible();
}

async function basicsAndServers(page: Page, workerName = 'w-1'): Promise<void> {
  await page.getByLabel('Clustername').fill('prod');
  await page.getByRole('button', { name: 'Weiter' }).click();

  await page.getByRole('checkbox', { name: 'cp-1 auswählen' }).check();
  await page.getByRole('checkbox', { name: `${workerName} auswählen` }).check();
  await expect(page.getByLabel(`Rolle von ${workerName}`)).toHaveValue('worker');
  await expect(page.getByTestId('selection-count')).toHaveText('2 Server ausgewählt');
  await page.getByRole('button', { name: 'Weiter' }).click();
}

test('read-only and operator users cannot create clusters', async ({ page }) => {
  await setup(page, { role: 'ROLE_OPERATOR' });
  await open(page);
  await expect(page.getByTestId('wizard-admin-only')).toBeVisible();
  await expect(page.getByTestId('provision-wizard')).toHaveCount(0);
});

test('creates a k3s cluster: configuration, preflight, plan, confirmation and progress', async ({
  page,
}) => {
  const calls = await setup(page);
  await open(page);

  // Step 1: name validation, distribution and version.
  await page.getByRole('button', { name: 'Weiter' }).click();
  await expect(page.getByText('Gib dem Cluster einen Namen.')).toBeVisible();
  await expect(page.getByText('keine Version freigegeben')).toBeVisible();
  await page.getByLabel('Version', { exact: true }).selectOption('v1.30.8+k3s1');
  await basicsAndServers(page);

  // Step 3: generated form with validation.
  await expect(page.getByLabel('Netzwerk-Plugin (CNI)')).toHaveValue('flannel');
  await page.getByLabel('Service-Netz').fill('10.42.0.0/16');
  await page.getByLabel('Zeitplan').fill('every day');
  await page.getByRole('button', { name: 'Prüfen und planen' }).click();
  await expect(page.getByText('Service-Netz und Pod-Netz überlappen sich.')).toBeVisible();
  await expect(page.getByText('Gib einen Cron-Ausdruck mit fünf Feldern ein')).toBeVisible();
  expect(calls.preflights).toHaveLength(0);
  await page.getByLabel('Service-Netz').fill('10.43.0.0/16');
  await page.getByLabel('Zeitplan').fill('0 */6 * * *');
  await page.getByLabel('Ingress-Controller').selectOption('none');
  await page.getByRole('button', { name: 'Prüfen und planen' }).click();

  // Step 4: preflight per server and plan preview.
  await expect(page.getByTestId('preflight-ok')).toContainText('1 Warnung');
  await expect(page.getByTestId('preflight-server-srv-2')).toContainText('1024 MiB < 2048 MiB');
  await expect(page.getByTestId('plan-summary')).toHaveText('create k3s cluster prod with 2 nodes');
  await expect(page.getByTestId('plan-warnings')).toContainText(
    'w-1 has less than 2048 MiB memory',
  );
  await expect(page.getByTestId(/^plan-batch-/)).toHaveCount(3);
  await expect(page.getByTestId('plan-destructive')).toHaveCount(0);

  const config = JSON.parse(String(calls.preflights[0]['configJson']));
  expect(config).toMatchObject({
    version: 'v1.30.8+k3s1',
    ingress: 'none',
    service_cidr: '10.43.0.0/16',
    etcd_snapshots: { schedule: '0 */6 * * *' },
  });
  expect(calls.plans[0]).toMatchObject({
    name: 'prod',
    distribution: 'k3s',
    members: [
      { serverId: 'srv-1', role: 'PROV_NODE_ROLE_CONTROL_PLANE' },
      { serverId: 'srv-2', role: 'PROV_NODE_ROLE_WORKER' },
    ],
  });

  await page.getByTestId('wizard-confirm').click();
  const dialog = page.getByRole('dialog', { name: 'Cluster prod aufsetzen?' });
  await dialog.getByRole('button', { name: 'Cluster aufsetzen' }).click();
  expect(calls.creates).toEqual([{ runId: 'run-1', confirm: true }]);

  await expect(page.getByTestId('run-progress')).toBeVisible();
  await expect(page.getByTestId('run-status')).toHaveText('Erfolgreich', { timeout: 15_000 });
  await expect(page.getByTestId('run-outcome')).toContainText(
    'Cluster aufsetzen ist abgeschlossen.',
  );
  await expect(page.getByTestId('job-progress')).toBeVisible();
});

test('blocking preflight checks stop before the plan', async ({ page }) => {
  const calls = await setup(page, { blockWorker: true });
  await open(page);
  await basicsAndServers(page);
  await page.getByRole('button', { name: 'Prüfen und planen' }).click();

  await expect(page.getByTestId('preflight-blocked')).toContainText(
    '1 Prüfung blockiert die Einrichtung.',
  );
  await expect(page.getByTestId('preflight-server-srv-2')).toContainText('agent is not connected');
  await expect(page.getByTestId('wizard-confirm')).toHaveCount(0);
  expect(calls.plans).toHaveLength(0);
});

test('the S3 snapshot target needs credentials, which are sent write-only', async ({ page }) => {
  const calls = await setup(page);
  await open(page);
  await basicsAndServers(page);

  await page.getByRole('checkbox', { name: 'Snapshots zusätzlich in S3 speichern' }).check();
  await page.getByLabel('S3-Endpunkt').fill('minio.example.com:9000');
  await page.getByLabel('Bucket').fill('etcd-backups');
  await page.getByRole('button', { name: 'Prüfen und planen' }).click();
  await expect(page.getByText('Gib Access Key und Secret Key für das S3-Ziel ein.')).toBeVisible();

  await page.getByLabel('Access Key').fill('AKIA123');
  await page.getByLabel('Secret Key').fill('s3cr3t');
  await page.getByRole('button', { name: 'Prüfen und planen' }).click();
  await expect(page.getByTestId('plan-preview')).toBeVisible();
  expect(calls.plans[0]['s3Credentials']).toEqual({ accessKey: 'AKIA123', secretKey: 's3cr3t' });
  expect(JSON.parse(String(calls.plans[0]['configJson']))['etcd_snapshots']['s3']).toEqual({
    endpoint: 'minio.example.com:9000',
    bucket: 'etcd-backups',
    insecure: false,
  });
});
