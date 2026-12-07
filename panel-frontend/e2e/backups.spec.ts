import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import { backupsHandlers, newBackupsCalls, SNAPSHOT_ID, type BackupsCalls } from './backups-mock';
import { login } from './services-mock';

/**
 * Backups (`/backups`, `/backups/ziele`, `/backups/jobs/:id`): targets with
 * sealed credentials, jobs with "jetzt sichern", the snapshot browser and
 * the restore with typed job name and fresh second factor. Routes from
 * features/backups.
 */
async function setup(page: Page): Promise<BackupsCalls> {
  const calls = newBackupsCalls();
  await mockConnect(page, backupsHandlers(calls));
  await login(page);
  return calls;
}

async function open(page: Page, path: string): Promise<void> {
  await page.goto(path);
  await page.waitForLoadState('networkidle');
  await expect(page).toHaveURL((url) => url.pathname === path);
}

test('targets: list shows only the key hint, create sends the credentials once', async ({
  page,
}) => {
  const calls = await setup(page);
  await open(page, '/backups/ziele');

  const row = page.getByTestId('backup-target-row');
  await expect(row).toHaveCount(1);
  await expect(row).toContainText('minio');
  await expect(row).toContainText('AKIA…WXYZ');

  await page.getByTestId('backup-target-create').click();
  const dialog = page.getByRole('dialog', { name: 'Speicherziel anlegen' });
  await dialog.locator('#bt-name').fill('wasabi');
  await dialog.locator('#bt-endpoint').fill('https://s3.wasabisys.com');
  await dialog.locator('#bt-bucket').fill('zenit-backups');
  await dialog.locator('#bt-access').fill('AKIAEXAMPLE0000');
  await dialog.locator('#bt-secret').fill('super-secret-value');
  await dialog.getByRole('button', { name: 'Speichern' }).click();
  await expect(dialog).toBeHidden();

  expect(calls.createTarget).toHaveLength(1);
  expect(calls.createTarget[0]).toMatchObject({
    name: 'wasabi',
    endpoint: 'https://s3.wasabisys.com',
    bucket: 'zenit-backups',
    accessKeyId: 'AKIAEXAMPLE0000',
    secretAccessKey: 'super-secret-value',
  });
  await expect(page.getByTestId('backup-target-row')).toHaveCount(2);
  await expect(page.locator('body')).not.toContainText('super-secret-value');
});

test('jobs: list with last run and failed restore test, run now', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/backups');

  const row = page.getByTestId('backup-job-row');
  await expect(row).toHaveCount(1);
  await expect(row).toContainText('web-nightly');
  await expect(row).toContainText('web-01');
  await expect(row).toContainText('Fehlgeschlagen');

  await page.getByRole('button', { name: 'web-nightly jetzt sichern' }).click();
  await expect.poll(() => calls.runJob.length).toBe(1);
  expect(calls.runJob[0]).toEqual({ id: 'j1' });
});

test('job detail: restore a snapshot with typed name and fresh second factor', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/backups/jobs/j1');

  await expect(page.getByTestId('backup-snapshot-row')).toHaveCount(1);
  await page
    .getByRole('button', { name: `Snapshot ${SNAPSHOT_ID.slice(0, 8)} wiederherstellen` })
    .click();
  const dialog = page.getByRole('dialog', { name: 'Snapshot von web-nightly wiederherstellen?' });
  const start = dialog.getByRole('button', { name: 'Wiederherstellung starten' });
  await expect(start).toBeDisabled();
  await dialog.locator('#br-confirm').fill('web-nightly');
  await expect(start).toBeEnabled();
  await start.click();

  const totp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await totp.getByLabel('Einmalcode').fill('654321');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toBeHidden();
  await expect(dialog).toBeHidden();

  expect(calls.totp).toBe(1);
  expect(calls.restore).toHaveLength(2);
  for (const req of calls.restore) {
    expect(req).toMatchObject({
      jobId: 'j1',
      serverId: 'srv-1',
      snapshotId: SNAPSHOT_ID,
      confirmName: 'web-nightly',
    });
    expect(String(req['targetPath'])).toMatch(/web-nightly-0193c6a0$/);
  }
});

test('job detail: start a restore test of a snapshot', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/backups/jobs/j1');

  await page.getByRole('button', { name: `Snapshot ${SNAPSHOT_ID.slice(0, 8)} testen` }).click();
  await expect.poll(() => calls.restoreTest.length).toBe(1);
  expect(calls.restoreTest[0]).toMatchObject({
    jobId: 'j1',
    serverId: 'srv-1',
    snapshotId: SNAPSHOT_ID,
  });
});
