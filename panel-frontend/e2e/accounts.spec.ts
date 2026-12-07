import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import {
  ED25519,
  ED25519_FP,
  accountsHandlers,
  login,
  newCalls,
  type AccountsCalls,
  type AccountsMockOptions,
} from './accounts-mock';

/**
 * Accounts: the server tab "Benutzer" (users table, system accounts, create
 * dialog, delete with typed name and fresh second factor, authorized keys
 * with foreign entries) and the SSH key library `/ssh-keys` (add with
 * validation feedback, assign to a cluster, sync with job progress).
 *
 * The tests open the routed pages `/servers/:id/accounts` (AccountsPage) and
 * `/ssh-keys` (SshKeysPage).
 */
async function setup(page: Page, options: AccountsMockOptions = {}): Promise<AccountsCalls> {
  const calls = newCalls();
  await mockConnect(page, accountsHandlers(calls, options));
  await login(page);
  return calls;
}

async function open(page: Page, path: string, heading: string): Promise<void> {
  await page.goto(path);
  await expect(page.getByRole('heading', { level: 1, name: heading })).toBeVisible();
}

const userNames = (page: Page) => page.getByTestId('user-name');

test('lists users, creates one and deletes one with a fresh second factor', async ({ page }) => {
  const calls = await setup(page, { freshMfaForDelete: true });
  await open(page, '/servers/srv-1/accounts', 'Benutzer');

  await expect(userNames(page)).toHaveText(['ada', 'deploy']);
  await expect(page.getByRole('row', { name: /ada/ })).toContainText('Mit Passwort');
  await page.getByRole('switch', { name: 'Systemkonten anzeigen' }).click();
  await expect(userNames(page)).toHaveText(['root', 'ada', 'deploy']);
  const root = page.getByTestId('user-row').filter({ hasText: 'root' });
  await expect(root).toContainText('Geschützt');
  await expect(root.getByRole('button', { name: 'root löschen' })).toHaveCount(0);

  // Create.
  await page.getByTestId('action-create-user').click();
  const create = page.getByRole('dialog', { name: 'Benutzer auf web-01 anlegen' });
  await create.getByRole('button', { name: 'Benutzer anlegen' }).click();
  await expect(create).toContainText('Gib einen Benutzernamen ein.');
  await create.getByLabel('Benutzername').fill('bob');
  await create.getByLabel('Beschreibung').fill('Bob Builder');
  await create.getByLabel('Login-Shell').selectOption('/bin/zsh');
  await create.getByLabel('Gruppen filtern').fill('dock');
  await create.getByRole('checkbox', { name: 'docker' }).check();
  await create.getByText('Mit Passwort', { exact: true }).click();
  await create.getByRole('button', { name: 'Benutzer anlegen' }).click();
  await expect(create).toBeHidden();
  await expect.poll(() => calls.create.length).toBe(1);
  expect(calls.create[0]).toMatchObject({
    serverId: 'srv-1',
    name: 'bob',
    shell: '/bin/zsh',
    comment: 'Bob Builder',
    groups: ['docker'],
    createHome: true,
    sudo: 'SUDO_MODE_PASSWORD',
  });
  await expect(userNames(page)).toContainText(['bob']);

  // Delete with typed name; the panel asks for a fresh second factor.
  await page.getByRole('button', { name: 'deploy löschen' }).click();
  const del = page.getByRole('dialog', { name: 'Benutzer deploy löschen?' });
  const confirm = del.getByRole('button', { name: 'Benutzer löschen' });
  await expect(confirm).toBeDisabled();
  await del.getByLabel('Benutzername zur Bestätigung').fill('deploy');
  await del.getByText('Home-Verzeichnis und Mail-Spool ebenfalls löschen').click();
  await confirm.click();
  const totp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await totp.getByLabel('Einmalcode').fill('654321');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toBeHidden();
  await expect.poll(() => calls.remove.length).toBe(2);
  expect(calls.remove[1]).toMatchObject({
    name: 'deploy',
    confirmName: 'deploy',
    removeHome: true,
  });
  expect(calls.totp).toBe(1);
  await expect(userNames(page)).not.toContainText(['deploy']);
});

test('shows managed and foreign keys of a user and adds a library key', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/servers/srv-1/accounts', 'Benutzer');

  await page.getByRole('button', { name: 'Schlüssel von deploy' }).click();
  const panel = page.getByTestId('authorized-keys');
  await expect(panel).toContainText('SSH-Schlüssel von deploy');
  await expect(panel.getByTestId('keys-sync')).toHaveText('Synchron');
  await expect(panel.getByTestId('managed-key-row')).toHaveCount(1);
  await expect(panel.getByTestId('managed-key-row')).toContainText(ED25519_FP);
  const foreign = panel.getByTestId('foreign-key-row');
  await expect(foreign).toContainText('old@admin');
  await expect(foreign.getByRole('button')).toHaveCount(0);

  await panel
    .getByLabel('Schlüssel aus der Bibliothek')
    .selectOption({ label: 'ci-runner (ssh-ed25519)' });
  await panel.getByTestId('add-key').click();
  await expect.poll(() => calls.setKeys.length).toBe(1);
  expect(calls.setKeys[0]).toMatchObject({
    serverId: 'srv-1',
    user: 'deploy',
    keyIds: ['key-1', 'key-2'],
  });
  await expect(panel.getByTestId('managed-key-row')).toHaveCount(2);
  await expect(panel.getByTestId('keys-sync')).toHaveText('Abweichung');
});

test('hides user and key changes for read-only users', async ({ page }) => {
  await setup(page, { role: 'ROLE_READONLY' });
  await open(page, '/servers/srv-1/accounts', 'Benutzer');
  await expect(userNames(page)).toHaveText(['ada', 'deploy']);
  await expect(page.getByTestId('action-create-user')).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'deploy bearbeiten' })).toHaveCount(0);
  await page.getByRole('button', { name: 'Schlüssel von deploy' }).click();
  await expect(page.getByTestId('authorized-keys')).toBeVisible();
  await expect(page.getByTestId('add-key')).toHaveCount(0);
});

test('key library: add with validation feedback, assign to a cluster and sync', async ({
  page,
}) => {
  const calls = await setup(page, { role: 'ROLE_OPERATOR' });
  await open(page, '/ssh-keys', 'SSH-Schlüssel');

  await expect(page.getByTestId('key-name')).toHaveText(['ada-laptop', 'ci-runner']);
  await expect(page.getByTestId('key-expiry')).toHaveText(['Unbegrenzt', /Läuft in [23] Tagen ab/]);

  // Add a key: invalid input first.
  await page.getByTestId('action-add-key').click();
  const add = page.getByRole('dialog', { name: 'Schlüssel hinzufügen' });
  await add.getByLabel('Name').fill('bob-desk');
  const pub = add.getByLabel('Öffentlicher Schlüssel');
  await pub.fill('ssh-dss AAAAB3NzaC1kc3M=');
  await pub.blur();
  await expect(add).toContainText('Der Schlüsseltyp „ssh-dss“ ist unbekannt.');
  await pub.fill(`${ED25519} bob@desk`);
  await expect(add.getByTestId('key-detected')).toContainText(ED25519_FP);
  await expect(add.getByTestId('key-detected')).toContainText('256 Bit');
  await add.getByRole('button', { name: 'Schlüssel hinzufügen' }).click();
  await expect(add).toBeHidden();
  await expect.poll(() => calls.createKey.length).toBe(1);
  expect(calls.createKey[0]).toMatchObject({
    name: 'bob-desk',
    ownerUserId: 'u1',
    publicKey: `${ED25519} bob@desk`,
  });
  await expect(page.getByTestId('key-name')).toHaveText(['ada-laptop', 'bob-desk', 'ci-runner']);

  // Assign ci-runner to a logical cluster.
  await page.getByRole('button', { name: 'ci-runner zuweisen' }).click();
  const assign = page.getByRole('dialog', { name: 'Schlüssel zuweisen' });
  await assign.getByRole('button', { name: 'Logischer Cluster' }).click();
  await assign.getByLabel('Logischer Cluster').selectOption({ label: 'prod-web' });
  await assign.getByLabel('Unix-Benutzer').fill('deploy');
  await assign.getByRole('button', { name: 'Zuweisen' }).click();
  await expect(assign).toBeHidden();
  await expect.poll(() => calls.assign.length).toBe(1);
  expect(calls.assign[0]).toMatchObject({
    keyId: 'key-2',
    target: { logicalClusterId: 'c1' },
    unixUser: 'deploy',
  });
  const job = page.getByTestId('job-progress');
  await expect(job.getByTestId('job-state')).toHaveText('Erfolgreich');
  await expect(job).toContainText('web-01: deploy: 1 key written');
  await expect(page.getByTestId('assignment-target')).toHaveText(['web-01', 'prod-web']);

  // Sync one assignment.
  await page.getByRole('button', { name: 'deploy auf web-01 abgleichen' }).click();
  await expect.poll(() => calls.sync.length).toBe(1);
  expect(calls.sync[0]).toMatchObject({ target: { serverId: 'srv-1' }, unixUsers: ['deploy'] });
});

test('key library is read-only for the readonly role', async ({ page }) => {
  await setup(page, { role: 'ROLE_READONLY' });
  await open(page, '/ssh-keys', 'SSH-Schlüssel');
  await expect(page.getByTestId('key-name')).toHaveText(['ada-laptop', 'ci-runner']);
  await expect(page.getByTestId('action-add-key')).toHaveCount(0);
  await expect(page.getByTestId('action-assign')).toHaveCount(0);
  await expect(page.getByRole('button', { name: /abgleichen$/ })).toHaveCount(0);
});
