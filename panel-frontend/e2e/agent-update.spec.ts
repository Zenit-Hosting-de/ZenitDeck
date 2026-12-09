import { expect, test, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, mockConnect } from './connect-mock';
import { SERVER, login, newCalls, updatesHandlers } from './updates-mock';

/**
 * Agent self-update (UpdateService.UpdateAgents): the agent panel of the
 * server updates tab (version, newer agent in the fleet, update with live
 * job progress, downgrade with retyped version and fresh second factor) and
 * the bulk update of the selected servers in the fleet overview.
 */

const FLEET_SERVERS = [
  { ...SERVER, agentVersion: '0.1.0' },
  { ...SERVER, id: 'srv-2', name: 'db-01', labels: { env: 'dev' }, agentVersion: '0.2.0' },
  {
    ...SERVER,
    id: 'srv-3',
    name: 'mail-01',
    status: 'SERVER_STATUS_OFFLINE',
    agentVersion: '0.2.0',
  },
];

interface AgentCalls {
  updateAgents: Record<string, unknown>[];
  totp: () => number;
}

async function setup(page: Page): Promise<AgentCalls> {
  const calls = newCalls();
  const updateAgents: Record<string, unknown>[] = [];
  const base = updatesHandlers(calls);
  // Fresh second factor only after a VerifyTotp following the login.
  let freshMfa = false;
  await mockConnect(page, {
    ...base,
    'AuthService/VerifyTotp': (body) => {
      const before = calls.totp;
      const res = base['AuthService/VerifyTotp'](body);
      if (calls.totp > before && !(res instanceof ConnectFailure)) {
        freshMfa = true;
      }
      return res;
    },
    'ServerService/ListServers': () => ({ servers: FLEET_SERVERS }),
    'ServerService/GetServer': (body) => ({
      server: FLEET_SERVERS.find((s) => s.id === (body as { id: string }).id) ?? SERVER,
    }),
    'UpdateService/UpdateAgents': (body) => {
      const req = body as { serverIds: string[]; version?: string; allowDowngrade?: boolean };
      updateAgents.push(req as Record<string, unknown>);
      if (req.allowDowngrade && !freshMfa) {
        return new ConnectFailure(
          'permission_denied',
          'fresh second factor required: verify your TOTP code again',
          403,
        );
      }
      const version = req.version || '0.2.0';
      return {
        version,
        targets: req.serverIds.map((id) => {
          const s = FLEET_SERVERS.find((x) => x.id === id)!;
          const skipped =
            s.status !== 'SERVER_STATUS_ONLINE'
              ? 'not connected'
              : s.agentVersion === version
                ? `already at version ${version}`
                : '';
          return {
            serverId: id,
            serverName: s.name,
            currentVersion: s.agentVersion,
            jobId: skipped ? '' : `a-${id}`,
            skippedReason: skipped,
          };
        }),
      };
    },
    'UpdateService/GetJob': (body) => {
      const id = (body as { jobId: string }).jobId;
      if (!id.startsWith('a-')) {
        return base['UpdateService/GetJob'](body);
      }
      return {
        job: {
          id,
          kind: 'updates.agent',
          state: 'JOB_STATE_SUCCEEDED',
          targetKind: 'server',
          targetId: id.slice(2),
          createdBy: 'admin',
          createdAt: new Date().toISOString(),
          lastMessage: 'agent reconnected with 0.2.0',
          percent: 100,
        },
      };
    },
    'UpdateService/WatchJob': (body) => {
      const id = (body as { jobId: string }).jobId;
      if (!id.startsWith('a-')) {
        return base['UpdateService/WatchJob'](body);
      }
      const at = (s: number) => new Date(Date.now() - 10_000 + s * 1000).toISOString();
      return new ConnectStream([
        { jobId: id, seq: '1', time: at(0), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_RUNNING' },
        {
          jobId: id,
          seq: '2',
          time: at(1),
          kind: 'JOB_EVENT_KIND_PROGRESS',
          state: 'JOB_STATE_RUNNING',
          message: 'download verified',
          percent: 50,
        },
        {
          jobId: id,
          seq: '3',
          time: at(2),
          kind: 'JOB_EVENT_KIND_STATE',
          state: 'JOB_STATE_SUCCEEDED',
          resultJson: '{"previous_version":"0.1.0","version":"0.2.0","updated":true}',
        },
      ]);
    },
  });
  await login(page);
  return { updateAgents, totp: () => calls.totp };
}

test('updates the agent of a server, downgrades with a fresh second factor', async ({ page }) => {
  const calls = await setup(page);
  await page.goto('/servers/srv-1/updates');
  await expect(page.getByRole('heading', { level: 1, name: 'Updates' })).toBeVisible();

  const panel = page.getByTestId('agent-panel');
  await expect(panel.getByTestId('agent-version')).toHaveText('0.1.0');
  await expect(panel.getByTestId('agent-freshness')).toHaveText('Neuere Version verfügbar');

  // Update to the newest release and follow the job.
  await panel.getByTestId('action-agent-update').click();
  const dialog = page.getByRole('dialog', { name: 'Agent von web-01 aktualisieren' });
  await expect(dialog).toContainText('0.1.0');
  await dialog.getByRole('button', { name: 'Aktualisierung starten' }).click();
  await expect(dialog).toBeHidden();
  await expect.poll(() => calls.updateAgents).toEqual([{ serverIds: ['srv-1'] }]);
  await expect(page.getByText('Agent-Aktualisierung gestartet.')).toBeVisible();
  const job = page.getByTestId('job-progress');
  await expect(job.getByTestId('job-state')).toHaveText('Erfolgreich');
  await expect(job).toContainText('download verified (50 %)');
  await expect(job).toContainText('Agent aktualisieren: erfolgreich abgeschlossen.');

  // Downgrade: explicit version, typed again, then the fresh second factor.
  await panel.getByTestId('action-agent-update').click();
  await dialog.getByLabel('Zielversion', { exact: true }).fill('0.0.9');
  await expect(dialog).toContainText('1 Server läuft mit einer neueren Version');
  await dialog.getByRole('checkbox', { name: 'Downgrade erlauben' }).check();
  await expect(dialog).toContainText('Ältere Agents können Sicherheitskorrekturen fehlen.');
  const go = dialog.getByRole('button', { name: 'Downgrade starten' });
  await go.click();
  await expect(dialog).toContainText('Die Eingabe stimmt nicht mit der Zielversion überein.');
  await dialog.getByLabel('Zur Bestätigung die Zielversion erneut eingeben').fill('0.0.9');
  await go.click();
  await expect(dialog).toBeHidden();

  const totp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await totp.getByLabel('Einmalcode').fill('654321');
  await totp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(totp).toBeHidden();

  await expect.poll(() => calls.updateAgents.length).toBe(3);
  expect(calls.updateAgents.slice(1)).toEqual([
    { serverIds: ['srv-1'], version: '0.0.9', allowDowngrade: true },
    { serverIds: ['srv-1'], version: '0.0.9', allowDowngrade: true },
  ]);
  expect(calls.totp()).toBe(1);
});

test('updates the agents of the selected servers in the fleet overview', async ({ page }) => {
  const calls = await setup(page);
  await page.goto('/updates');
  await expect(page.getByRole('heading', { level: 1, name: 'Updates' })).toBeVisible();

  const row = (name: string) => page.getByRole('row', { name: new RegExp(name) });
  await expect(row('web-01').getByTestId('fleet-agent')).toContainText('0.1.0');
  await expect(row('web-01').getByTestId('fleet-agent')).toContainText('Neuere Version verfügbar');
  await expect(row('db-01').getByTestId('fleet-agent')).toHaveText('0.2.0');

  const action = page.getByTestId('action-agent-update');
  await expect(action).toBeDisabled();
  await page.getByLabel('web-01 auswählen').check();
  await page.getByLabel('mail-01 auswählen').check();
  await expect(action).toHaveText(/Agents aktualisieren \(2 Server\)/);
  await action.click();

  const dialog = page.getByRole('dialog', { name: 'Agents von 2 Servern aktualisieren' });
  await dialog.getByRole('button', { name: 'Aktualisierung starten' }).click();
  await expect(dialog).toBeHidden();
  await expect
    .poll(() => calls.updateAgents)
    .toEqual([{ serverIds: ['srv-1', 'srv-3'] }]);
  await expect(
    page.getByText('Agent-Aktualisierung für 1 Server gestartet, 1 übersprungen.'),
  ).toBeVisible();

  const results = page.getByTestId('agent-update-results');
  await expect(results).toContainText('Agent-Aktualisierung auf 0.2.0');
  const rows = results.getByTestId('agent-result-row');
  await expect(rows).toHaveCount(2);
  await expect(rows.filter({ hasText: 'web-01' })).toContainText('Erfolgreich');
  await expect(rows.filter({ hasText: 'mail-01' })).toContainText('Übersprungen');
  await expect(rows.filter({ hasText: 'mail-01' })).toContainText('not connected');
  // The single job opened its live progress.
  await expect(page.getByTestId('job-progress')).toContainText(
    'Agent aktualisieren: erfolgreich abgeschlossen.',
  );
});
