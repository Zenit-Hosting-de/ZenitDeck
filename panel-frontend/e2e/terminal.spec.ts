import { expect, test, type Page } from '@playwright/test';
import { ConnectFailure, mockConnect } from './connect-mock';
import { login } from './services-mock';
import {
  mockTerminalSocket,
  terminalHandlers,
  type FakeTerminalServer,
  type TerminalCalls,
  type TerminalMockOptions,
} from './terminal-mock';

/**
 * Web terminal: fresh second factor, WebSocket session with input, resize
 * and exit, the session list and the replay of a recording.
 *
 * The tests open the routes `/servers/:id/terminal` and
 * `/audit/terminal-sessions`.
 */
async function setup(
  page: Page,
  options: TerminalMockOptions = {},
): Promise<{ calls: TerminalCalls; socket: FakeTerminalServer }> {
  const calls: TerminalCalls = { tickets: [], verifyTotp: 0, listSessions: [], recordings: [] };
  await mockConnect(page, terminalHandlers(options, calls));
  const socket = await mockTerminalSocket(page);
  await login(page);
  return { calls, socket };
}

async function open(page: Page, path: string): Promise<void> {
  await page.goto(path);
  await expect(page).toHaveURL(new RegExp(`${path}$`));
}

test('opens a terminal after the fresh second factor, types, resizes and exits', async ({
  page,
}) => {
  const { calls, socket } = await setup(page, { freshMfaFirst: 1 });
  await open(page, '/servers/srv-1/terminal');
  await expect(page.getByRole('heading', { level: 1, name: 'Terminal' })).toBeVisible();
  await expect(page.getByText('Interaktive Shell auf web-01')).toBeVisible();

  const account = page.getByRole('combobox', { name: 'Anmelden als' });
  await account.fill('deploy');
  await account.press('Tab');
  await page.getByRole('button', { name: 'Verbinden' }).click();

  // The panel asks for a fresh second factor first.
  const dialog = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await expect(dialog).toBeVisible();
  await dialog.getByLabel('Einmalcode').fill('654321');
  await dialog.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(dialog).toBeHidden();

  const status = page.getByTestId('terminal-status');
  await expect(status).toContainText('Verbunden');
  await expect(status).toContainText('Sitzung wird aufgezeichnet');
  await expect(status).toContainText(/Dauer 0:0\d/);
  expect(calls.verifyTotp).toBe(1);
  expect(calls.tickets).toHaveLength(2);
  expect(calls.tickets[1]).toMatchObject({ serverId: 'srv-1', loginUser: 'deploy' });
  expect(Number(calls.tickets[1]['cols'])).toBeGreaterThan(10);
  expect(socket.urls[0]).toMatch(/\/ws\/terminal\?ticket=ticket-1$/);

  const screen = page.getByRole('log', { name: 'Terminal von web-01' });
  await expect(screen).toContainText('root@web-01:~#');
  await expect(screen).toBeFocused();

  // Raw keys go to the shell as binary frames; the echo comes back.
  await page.keyboard.type('uptime');
  await page.keyboard.press('Enter');
  await expect(screen).toContainText('ran: uptime');
  expect(socket.inputs.join('')).toBe('uptime\r');
  await page.keyboard.press('Control+c');
  await expect.poll(() => socket.inputs.at(-1)).toBe('\x03');

  // The input line sends a whole line.
  await page.getByLabel('Befehlszeile').fill('whoami');
  await page.getByRole('button', { name: 'Zeile senden' }).click();
  await expect(screen).toContainText('ran: whoami');

  // Resizing the window sends a debounced resize.
  const before = socket.controls.length;
  await page.setViewportSize({ width: 900, height: 700 });
  await expect
    .poll(() => socket.controls.slice(before).some((c) => c['type'] === 'resize'))
    .toBe(true);
  const resize = socket.controls.filter((c) => c['type'] === 'resize').at(-1)!;
  expect(Number(resize['cols'])).toBeGreaterThan(0);
  expect(Number(resize['rows'])).toBeGreaterThan(0);

  // "exit" ends the shell.
  await screen.focus();
  await page.keyboard.type('exit');
  await page.keyboard.press('Enter');
  await expect(page.getByTestId('terminal-ended')).toContainText('Exit-Code 0');
  await expect(status).toContainText('Getrennt');
  await expect(status).not.toContainText('Sitzung wird aufgezeichnet');

  // Reconnect asks for a new ticket and opens a new WebSocket.
  await page.getByRole('button', { name: 'Erneut verbinden' }).click();
  await expect(status).toContainText('Verbunden');
  expect(socket.urls).toHaveLength(2);
  expect(socket.urls[1]).toMatch(/ticket=ticket-2$/);

  // "Trennen" closes cleanly.
  await page.getByRole('button', { name: 'Trennen' }).click();
  await expect(page.getByTestId('terminal-ended')).toContainText(
    'Du hast die Verbindung getrennt.',
  );
});

test('maps a disabled agent policy to a readable error', async ({ page }) => {
  await setup(page, {
    ticketFailure: new ConnectFailure(
      'failed_precondition',
      "the terminal is disabled by the server's local policy",
      400,
    ),
  });
  await open(page, '/servers/srv-1/terminal');
  await page.getByRole('button', { name: 'Verbinden' }).click();
  await expect(page.getByTestId('terminal-error')).toContainText(
    'Der Server erlaubt kein Terminal',
  );
  await expect(page.getByRole('button', { name: 'Erneut verbinden' })).toBeVisible();
});

test('lists recorded sessions and replays a recording', async ({ page }) => {
  const { calls } = await setup(page);
  await open(page, '/audit/terminal-sessions');
  await expect(page.getByRole('heading', { level: 1, name: 'Terminal-Sitzungen' })).toBeVisible();
  const rows = page.getByTestId('session-row');
  await expect(rows).toHaveCount(2);
  await expect(rows.nth(0)).toContainText('Läuft');
  await expect(rows.nth(1)).toContainText('Shell beendet, Exit-Code 0');
  await expect(rows.nth(1)).toContainText('5:30');
  expect(calls.listSessions[0]).toMatchObject({ pageSize: 50 });

  await rows
    .nth(1)
    .getByRole('link', { name: /Aufzeichnung von admin auf web-01/ })
    .click();
  await expect(page).toHaveURL(/\/audit\/terminal-sessions\/sess-1$/);
  await expect(page.getByTestId('replay-header')).toContainText('80 × 24');
  expect(calls.recordings[0]).toMatchObject({ sessionId: 'sess-1' });

  await page.getByRole('button', { name: '8×' }).click();
  await page.getByTestId('replay-toggle').click();
  const screen = page.getByRole('log', { name: 'Wiedergabe der Terminal-Sitzung' });
  await expect(screen).toContainText('load average: 0.10');
  await expect(page.getByTestId('replay-position')).toContainText('Ende der Aufzeichnung');
  await expect(page.getByRole('link', { name: 'Aufzeichnung herunterladen' })).toHaveAttribute(
    'download',
    'terminal-sess-1.cast',
  );
});
