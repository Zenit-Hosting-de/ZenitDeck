import type { Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';
import { SERVER, USER } from './services-mock';

/**
 * Mock data and handlers for the gameserver e2e tests (GameserverService
 * plus UpdateService jobs) on top of connect-mock.ts. Messages are in the
 * proto3 JSON form (64-bit integers as strings, enums by name).
 */

const setting = (o: Record<string, unknown>) => ({ type: 'GAMESERVER_SETTING_TYPE_STRING', ...o });

export const MINECRAFT = {
  id: 'minecraft-java',
  name: 'Minecraft (Java Edition)',
  description: 'Official Minecraft Java Edition server.',
  installer: 'minecraft',
  console: 'rcon',
  playersSupported: true,
  defaultVersion: 'latest',
  versionLabel: 'Minecraft-Version, "latest" = neueste',
  minMemoryMb: 2048,
  revision: 1,
  settings: [
    setting({
      key: 'eula',
      label: 'Minecraft-EULA akzeptiert',
      type: 'GAMESERVER_SETTING_TYPE_ENUM',
      options: ['true'],
      required: true,
    }),
    setting({ key: 'motd', label: 'Begrüßung', defaultValue: 'A ZenitDeck server', maxLength: 59 }),
    setting({
      key: 'max_players',
      label: 'Max. Spieler',
      type: 'GAMESERVER_SETTING_TYPE_INT',
      defaultValue: '20',
      min: '1',
      max: '500',
    }),
    setting({
      key: 'port',
      label: 'Spielport',
      type: 'GAMESERVER_SETTING_TYPE_PORT',
      defaultValue: '25565',
    }),
    setting({
      key: 'rcon_password',
      label: 'RCON-Passwort',
      type: 'GAMESERVER_SETTING_TYPE_SECRET',
      minLength: 12,
      maxLength: 64,
    }),
    setting({
      key: 'pvp',
      label: 'PvP',
      type: 'GAMESERVER_SETTING_TYPE_BOOL',
      defaultValue: 'true',
    }),
    setting({ key: 'level_name', label: 'Weltname', defaultValue: 'world', immutable: true }),
  ],
  ports: [{ name: 'game', protocol: 'tcp', setting: 'port' }],
};

const VALHEIM = {
  id: 'valheim',
  name: 'Valheim',
  description: 'Valheim dedicated server via SteamCMD.',
  installer: 'steamcmd',
  steamAppId: 896660,
  console: 'none',
  defaultVersion: 'public',
  minMemoryMb: 4096,
  settings: [setting({ key: 'world', label: 'Welt', defaultValue: 'Dedicated' })],
};

/** Requests the handlers received, for assertions. */
export interface GameserversCalls {
  actions: { method: string; body: Record<string, unknown> }[];
}

export function newGameserversCalls(): GameserversCalls {
  return { actions: [] };
}

function instance(overrides: Record<string, unknown> = {}) {
  return {
    id: 'gs-1',
    serverId: 'srv-1',
    serverName: 'web-01',
    name: 'mc1',
    templateId: 'minecraft-java',
    templateName: 'Minecraft (Java Edition)',
    gameVersion: '1.21.3',
    state: 'GAMESERVER_INSTANCE_STATE_INSTALLED',
    status: 'GAMESERVER_RUN_STATUS_RUNNING',
    ports: [{ name: 'game', protocol: 'tcp', port: 25565 }],
    settings: {
      eula: 'true',
      motd: 'Hallo',
      max_players: '20',
      port: '25565',
      pvp: 'true',
      level_name: 'world',
    },
    secretKeys: ['rcon_password'],
    playersKnown: true,
    playersOnline: 2,
    playersMax: 20,
    installedBuild: '1.21.3',
    latestBuild: '1.21.4',
    updateAvailable: true,
    version: 3,
    serverConnected: true,
    createdBy: 'admin',
    createdAt: '2026-12-01T08:00:00Z',
    ...overrides,
  };
}

function jobEvents(jobId: string) {
  const at = (s: number) => new Date(Date.now() - 10_000 + s * 1000).toISOString();
  return [
    { jobId, seq: '1', time: at(0), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_RUNNING' },
    {
      jobId,
      seq: '2',
      time: at(1),
      kind: 'JOB_EVENT_KIND_PROGRESS',
      state: 'JOB_STATE_RUNNING',
      message: 'downloading server.jar',
      percent: 50,
    },
    {
      jobId,
      seq: '3',
      time: at(2),
      kind: 'JOB_EVENT_KIND_STATE',
      state: 'JOB_STATE_SUCCEEDED',
      resultJson: '{}',
    },
  ];
}

/** Handlers for auth, servers and GameserverService (stateful). */
export function gameserversHandlers(
  calls: GameserversCalls,
  user = USER,
): Record<string, ConnectHandler> {
  let signedIn = false;
  const instances = [instance()];
  const record = (method: string, body: unknown) => {
    calls.actions.push({ method, body: body as Record<string, unknown> });
  };
  const find = (body: unknown) => instances.find((i) => i.id === (body as { id: string }).id);
  return {
    'AuthService/Me': () =>
      signedIn ? { user } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      signedIn = true;
      return { user };
    },
    'ServerService/ListServers': () => ({
      servers: [SERVER, { ...SERVER, id: 'srv-2', name: 'game-02' }],
    }),
    'ServerService/GetServer': () => ({ server: SERVER }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'GameserverService/ListTemplates': () => ({ templates: [MINECRAFT, VALHEIM] }),
    'GameserverService/ListInstances': () => ({ instances }),
    'GameserverService/GetInstance': (body) => {
      const i = find(body);
      return i ? { instance: i } : new ConnectFailure('not_found', 'gameserver instance', 404);
    },
    'GameserverService/CreateInstance': (body) => {
      record('CreateInstance', body);
      const b = body as { name: string; serverId: string; templateId: string };
      if (b.name === 'mc1') {
        return new ConnectFailure(
          'already_exists',
          'an instance with this name exists on the server',
          409,
        );
      }
      const created = instance({
        id: 'gs-new',
        name: b.name,
        serverId: b.serverId,
        state: 'GAMESERVER_INSTANCE_STATE_INSTALLED',
        status: 'GAMESERVER_RUN_STATUS_RUNNING',
        updateAvailable: false,
      });
      instances.push(created);
      return {
        instance: { ...created, state: 'GAMESERVER_INSTANCE_STATE_INSTALLING' },
        jobId: 'job-install',
      };
    },
    'GameserverService/StopInstance': (body) => {
      record('StopInstance', body);
      const i = find(body)!;
      Object.assign(i, { status: 'GAMESERVER_RUN_STATUS_STOPPED', playersKnown: false });
      return { instance: i };
    },
    'GameserverService/StartInstance': (body) => {
      record('StartInstance', body);
      const i = find(body)!;
      Object.assign(i, { status: 'GAMESERVER_RUN_STATUS_RUNNING' });
      return { instance: i };
    },
    'GameserverService/RestartInstance': (body) => {
      record('RestartInstance', body);
      return { instance: find(body) };
    },
    'GameserverService/UpdateInstance': (body) => {
      record('UpdateInstance', body);
      const i = find(body)!;
      const b = body as { settings?: Record<string, string> };
      const pub = { ...(b.settings ?? {}) };
      delete pub['rcon_password'];
      Object.assign(i, { settings: { ...i.settings, ...pub }, version: i.version + 1 });
      return { instance: i };
    },
    'GameserverService/UpdateGame': (body) => {
      record('UpdateGame', body);
      return { jobId: 'job-update' };
    },
    'GameserverService/CheckGameUpdates': (body) => {
      record('CheckGameUpdates', body);
      return { jobId: 'job-check' };
    },
    'GameserverService/DeleteInstance': (body) => {
      record('DeleteInstance', body);
      const idx = instances.findIndex((i) => i.id === (body as { id: string }).id);
      instances.splice(idx, 1);
      return { jobId: 'job-delete' };
    },
    'GameserverService/SendConsoleCommand': (body) => {
      record('SendConsoleCommand', body);
      return { output: 'There are 2 of a max of 20 players online: alex, steve' };
    },
    'GameserverService/CreateConsoleTicket': (body) => {
      record('CreateConsoleTicket', body);
      return {
        ticket: 'zdgt_ticket',
        expiresAt: new Date(Date.now() + 30_000).toISOString(),
        path: '/ws/gameservers/console',
      };
    },
    'UpdateService/GetJob': (body) => {
      const id = (body as { jobId: string }).jobId;
      return {
        job: {
          id,
          kind: 'gameservers.' + id.replace('job-', ''),
          state: 'JOB_STATE_RUNNING',
          targetKind: 'gameserver',
          targetId: 'gs-1',
          createdBy: 'admin',
          createdAt: new Date().toISOString(),
          percent: -1,
        },
      };
    },
    'UpdateService/WatchJob': (body) =>
      new ConnectStream(jobEvents((body as { jobId: string }).jobId)),
  };
}

/** Answers the console WebSocket: journal lines, then echoes every command. */
export async function mockConsoleSocket(page: Page): Promise<{ urls: string[]; inputs: string[] }> {
  const urls: string[] = [];
  const inputs: string[] = [];
  await page.routeWebSocket(/\/ws\/gameservers\/console/, (ws) => {
    urls.push(ws.url());
    ws.send(
      Buffer.from(
        '[Server thread/INFO]: Done (3.2s)!\n[Server thread/INFO]: alex joined the game\n',
      ),
    );
    ws.onMessage((msg) => {
      const m = JSON.parse(String(msg)) as { type: string; data: string };
      inputs.push(m.data);
      ws.send(Buffer.from(`> ${m.data}\nThere are 2 of a max of 20 players online: alex, steve\n`));
    });
  });
  return { urls, inputs };
}
