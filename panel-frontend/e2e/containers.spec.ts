import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import {
  containersHandlers,
  mockLogSocket,
  newContainersCalls,
  type ContainersCalls,
} from './containers-mock';
import { login } from './services-mock';

/**
 * Containers tab (`/servers/:id/container`) and Compose stacks (`/compose`).
 * Both routes come from features/containers and features/compose.
 */
async function setup(page: Page): Promise<ContainersCalls> {
  const calls = newContainersCalls();
  await mockConnect(page, containersHandlers(calls));
  await login(page);
  return calls;
}

async function open(page: Page, path: string): Promise<void> {
  await page.goto(path);
  await page.waitForLoadState('networkidle');
  await expect(page).toHaveURL((url) => url.pathname === path);
}

test('containers: runtime, table, stop, remove with name confirmation', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/servers/srv-1/container');

  await expect(page.getByTestId('container-runtime')).toContainText('27.3.1');
  await expect(page.getByTestId('containers-count')).toHaveText('2 Container');
  const web = page.getByRole('row', { name: /web/ });
  await expect(web).toContainText('Läuft');
  await expect(web).toContainText('0.0.0.0:8080→80/tcp');
  await expect(web).toContainText('shop/web');

  await page.getByRole('button', { name: 'Aktionen für web' }).click();
  await page.getByRole('menuitem', { name: 'Stoppen' }).click();
  await page
    .getByRole('dialog', { name: 'web stoppen?' })
    .getByRole('button', { name: 'Stoppen' })
    .click();
  await expect.poll(() => calls.actions.map((a) => a.method)).toContain('StopContainer');
  await expect(web).toContainText('Beendet');

  await page.getByRole('button', { name: 'Aktionen für db' }).click();
  await page.getByRole('menuitem', { name: 'Entfernen' }).click();
  const dialog = page.getByRole('dialog', { name: 'Container db entfernen?' });
  const confirm = dialog.getByRole('button', { name: 'Endgültig entfernen' });
  await expect(confirm).toBeDisabled();
  await dialog.getByLabel('Name zur Bestätigung').fill('db');
  await confirm.click();
  await expect
    .poll(() => calls.actions.find((a) => a.method === 'RemoveContainer')?.body['confirmName'])
    .toBe('db');
  await expect(page.getByTestId('containers-count')).toHaveText('1 Container');
});

test('containers: details mask the environment and stream logs', async ({ page }) => {
  await setup(page);
  const urls = await mockLogSocket(page);
  await open(page, '/servers/srv-1/container');

  await page.getByRole('button', { name: 'Details von web anzeigen' }).click();
  const detail = page.getByTestId('container-detail');
  await expect(detail).toContainText('nginx -g daemon off;');
  await detail.getByRole('tab', { name: 'Umgebung' }).click();
  await expect(detail).toContainText('SECRET_TOKEN');
  await expect(detail.getByTestId('env-masked').first()).toHaveText('••••••••');

  await detail.getByRole('tab', { name: 'Logs' }).click();
  await detail.getByRole('button', { name: 'Logs verfolgen' }).click();
  await expect(detail.getByRole('log')).toContainText('upstream timed out');
  expect(urls[0]).toContain('/ws/containers/logs?ticket=tkt');
});

test('containers: images pull validates the reference', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/servers/srv-1/container');
  await page.getByRole('tab', { name: 'Images' }).click();
  await expect(page.getByRole('row', { name: /nginx:1\.27/ })).toBeVisible();
  const ref = page.getByLabel('Image-Referenz');
  await ref.fill('nginx; rm -rf /');
  await expect(page.getByRole('button', { name: 'Image ziehen' })).toBeDisabled();
  await ref.fill('docker.io/library/redis:7');
  await page.getByRole('button', { name: 'Image ziehen' }).click();
  await expect
    .poll(() => calls.actions.find((a) => a.method === 'PullImage')?.body['reference'])
    .toBe('docker.io/library/redis:7');
});

test('compose: list, edit env and deploy with progress', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/compose');
  await page.getByRole('link', { name: 'Stack shop öffnen' }).click();
  await expect(page).toHaveURL(/\/compose\/st-1$/);
  await expect(page.getByTestId('code-editor')).toHaveValue(/nginx:1\.27/);

  await page.getByRole('button', { name: 'Variable hinzufügen' }).click();
  await page.getByLabel('Variable 2').fill('API_KEY');
  await page.getByLabel('Wert API_KEY').fill('s3cret');
  await expect(page.getByLabel('Wert API_KEY')).toHaveAttribute('type', 'password');
  await page.getByRole('button', { name: 'DB_PASSWORD entfernen' }).click();
  await page.getByRole('button', { name: 'Speichern' }).click();
  await expect
    .poll(() => calls.actions.find((a) => a.method === 'UpdateStack')?.body)
    .toMatchObject({
      expectedVersion: 3,
      env: { API_KEY: 's3cret' },
      removeEnvKeys: ['DB_PASSWORD'],
    });

  await page.getByTestId('stack-deploy').click();
  const dialog = page.getByRole('dialog', { name: 'shop ausrollen' });
  await expect(dialog.getByRole('checkbox', { name: 'web-01' })).toBeChecked();
  await dialog.getByRole('button', { name: 'Ausrollen' }).click();
  await expect(dialog.getByTestId('deploy-progress')).toHaveText(
    '1 von 1 Servern erfolgreich ausgerollt.',
    { timeout: 15_000 },
  );
  expect(calls.actions.find((a) => a.method === 'DeployStack')?.body['serverIds']).toEqual([
    'srv-1',
  ]);
});
