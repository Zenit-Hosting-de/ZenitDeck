import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import {
  gameserversHandlers,
  mockConsoleSocket,
  newGameserversCalls,
  type GameserversCalls,
} from './gameservers-mock';
import { login } from './services-mock';

/**
 * Gameserver pages (`/gameservers`, `/gameservers/new`, `/gameservers/:id`)
 * from features/gameservers.
 */
async function setup(page: Page): Promise<GameserversCalls> {
  const calls = newGameserversCalls();
  await mockConnect(page, gameserversHandlers(calls));
  await login(page);
  return calls;
}

async function open(page: Page, path: string): Promise<void> {
  await page.goto(path);
  await page.waitForLoadState('networkidle');
  await expect(page).toHaveURL((url) => url.pathname === path);
}

const methods = (calls: GameserversCalls) => calls.actions.map((a) => a.method);

test('gameserver list shows status and starts the update check', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/gameservers');

  const row = page.getByTestId('gameserver-row-mc1');
  await expect(row).toContainText('Läuft');
  await expect(row).toContainText('2 von 20');
  await expect(row).toContainText('25565/tcp');
  await expect(row).toContainText('Update verfügbar');

  await page.getByRole('button', { name: 'Updates prüfen' }).click();
  await expect.poll(() => methods(calls)).toContain('CheckGameUpdates');
  await expect(page.getByTestId('job-state')).toContainText('Erfolgreich');
});

test('create wizard validates and installs a Minecraft server', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/gameservers/new');

  await page.getByTestId('game-minecraft-java').click();
  await page.getByRole('button', { name: 'Weiter' }).click();

  await page.getByLabel('Server', { exact: true }).selectOption({ label: 'game-02' });
  await page.getByLabel('Instanzname').fill('Bad Name');
  await page.getByLabel('Instanzname').blur();
  await expect(page.getByText('Nutze 1 bis 26 Kleinbuchstaben')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Weiter' })).toBeDisabled();
  await page.getByLabel('Instanzname').fill('survival');
  await page.getByLabel('Version').fill('1.21.4');
  await page.getByRole('button', { name: 'Weiter' }).click();

  // EULA is required: the first attempt shows the error.
  await page.getByRole('button', { name: 'Anlegen und installieren' }).click();
  await expect(page.getByText('Dieser Wert ist erforderlich.')).toBeVisible();
  expect(methods(calls)).not.toContain('CreateInstance');

  await page.getByLabel('Minecraft-EULA akzeptiert').selectOption('true');
  await page.getByLabel('Spielport').fill('80');
  await page.getByRole('button', { name: 'Anlegen und installieren' }).click();
  await expect(page.getByText('Gib einen Port von 1024 bis 65535 ein.')).toBeVisible();
  await page.getByLabel('Spielport').fill('25600');
  await page.getByLabel('RCON-Passwort').fill('very-secret-pass');
  await page.getByRole('button', { name: 'Anlegen und installieren' }).click();

  await expect.poll(() => methods(calls)).toContain('CreateInstance');
  const body = calls.actions.find((a) => a.method === 'CreateInstance')!.body;
  expect(body).toMatchObject({
    serverId: 'srv-2',
    name: 'survival',
    templateId: 'minecraft-java',
    gameVersion: '1.21.4',
    start: true,
    settings: { eula: 'true', port: '25600', rcon_password: 'very-secret-pass' },
  });
  await expect(page).toHaveURL(/\/gameservers\/gs-new\?auftrag=job-install/);
  await expect(page.getByTestId('job-progress')).toBeVisible();
});

test('detail: stop, start, settings, console, update and delete', async ({ page }) => {
  const calls = await setup(page);
  const socket = await mockConsoleSocket(page);
  await open(page, '/gameservers/gs-1');

  await expect(page.getByTestId('gameserver-status')).toHaveText('Läuft');
  await expect(page.getByTestId('gameserver-facts')).toContainText('1.21.4');

  await page.getByRole('button', { name: 'Stoppen' }).click();
  await expect(page.getByTestId('gameserver-status')).toHaveText('Gestoppt');
  await page.getByRole('button', { name: 'Starten' }).click();
  await expect(page.getByTestId('gameserver-status')).toHaveText('Läuft');
  expect(methods(calls)).toEqual(expect.arrayContaining(['StopInstance', 'StartInstance']));

  // Settings: immutable world name is read-only, only changes are sent.
  await page.getByRole('tab', { name: 'Einstellungen' }).click();
  await expect(page.getByRole('textbox', { name: 'Weltname' })).toHaveAttribute('readonly', '');
  await page.getByRole('textbox', { name: 'Begrüßung' }).fill('Willkommen');
  await page.getByRole('button', { name: 'Einstellungen speichern' }).click();
  await expect.poll(() => methods(calls)).toContain('UpdateInstance');
  expect(calls.actions.find((a) => a.method === 'UpdateInstance')!.body).toMatchObject({
    id: 'gs-1',
    expectedVersion: 3,
    settings: { motd: 'Willkommen' },
    restart: true,
  });

  // Console over the WebSocket.
  await page.getByRole('tab', { name: 'Konsole' }).click();
  await page.getByRole('button', { name: 'Konsole öffnen' }).click();
  await expect(page.getByTestId('console-state')).toHaveText('Verbunden');
  const log = page.getByLabel('Serverlog');
  await expect(log).toContainText('alex joined the game');
  await page.getByLabel('Befehl').fill('list');
  await page.getByLabel('Befehl').press('Enter');
  await expect(log).toContainText('2 of a max of 20 players online');
  expect(socket.inputs).toEqual(['list']);
  expect(socket.urls[0]).toContain('/ws/gameservers/console?ticket=zdgt_ticket');

  // Game update as a job.
  await page.getByRole('button', { name: 'Spiel aktualisieren' }).click();
  const upd = page.getByRole('dialog', { name: 'mc1 aktualisieren' });
  await upd.getByLabel('Version').fill('1.21.4');
  await upd.getByRole('button', { name: 'Aktualisieren' }).click();
  await expect
    .poll(() => calls.actions.find((a) => a.method === 'UpdateGame')?.body['gameVersion'])
    .toBe('1.21.4');
  await expect(page.getByTestId('job-progress')).toBeVisible();

  // Delete needs the name.
  await page.getByRole('button', { name: 'Löschen' }).click();
  const del = page.getByRole('dialog', { name: 'Gameserver mc1 löschen?' });
  const confirm = del.getByRole('button', { name: 'Endgültig löschen' });
  await expect(confirm).toBeDisabled();
  await del.getByLabel('Name zur Bestätigung').fill('mc1');
  await confirm.click();
  await expect
    .poll(() => calls.actions.find((a) => a.method === 'DeleteInstance')?.body['confirmName'])
    .toBe('mc1');
  await expect(page).toHaveURL(/\/gameservers$/);
});
