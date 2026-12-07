import { expect, test, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, mockConnect, type ConnectHandler } from './connect-mock';

const user = { id: 'u1', username: 'admin', displayName: 'Ada Admin', role: 'ROLE_ADMIN' };
const GIB = 1024 ** 3;

const server = (id: string, name: string, labels: Record<string, string>) => ({
  id,
  name,
  status: 'SERVER_STATUS_ONLINE',
  labels,
  agentVersion: '0.1.0',
  lastSeenAt: new Date().toISOString(),
  createdAt: '2026-12-01T08:00:00Z',
  inventory: {
    hostname: `${name}.example`,
    osName: 'Debian GNU/Linux',
    osVersion: '13',
    kernel: '6.12.0',
    arch: 'amd64',
    cpuCount: 4,
    cpuModel: 'AMD EPYC',
    memoryTotalBytes: String(8 * GIB),
  },
});

/** A metric sample in the proto3 JSON form (64-bit integers as strings). */
const sample = (cpu: number, diskUsedPercent: number) => ({
  time: new Date().toISOString(),
  cpuPercent: cpu,
  load1: 0.52,
  load5: 0.4,
  load15: 0.31,
  memTotalBytes: String(8 * GIB),
  memUsedBytes: String(2 * GIB),
  disks: [
    { mountpoint: '/', device: '/dev/vda1', fstype: 'ext4', totalBytes: '1000', usedBytes: String(diskUsedPercent * 10) },
  ],
  net: [{ interface: 'eth0', rxBytesPerSec: 2048, txBytesPerSec: 512 }],
  uptimeSeconds: String(3 * 86400 + 4 * 3600),
  processCount: 123,
});

const VERIFIED_COMMAND = [
  'curl -fsSL -o install.sh https://deck.example/install.sh',
  'bash install.sh --show-key   # must print sha256:5f1e9a',
  'sudo env ZENITDECK_ENROLL_TOKEN=tok-1 bash install.sh --ca sha256:ca',
].join('\n');

const SERVERS = [server('srv-1', 'web-01', { env: 'prod' }), server('srv-2', 'db-01', { env: 'dev' })];
const LATEST: Record<string, ReturnType<typeof sample>> = {
  'srv-1': sample(42.5, 97),
  'srv-2': sample(5, 30),
};

/** Series of a QueryRange answer: one point per minute over the last hour. */
function series(name: string, unit: string, value: (i: number) => number) {
  const now = Date.now();
  return {
    name,
    unit,
    points: Array.from({ length: 60 }, (_, i) => ({
      time: new Date(now - (60 - i) * 60_000).toISOString(),
      value: value(i),
    })),
  };
}

function baseHandlers(ranges: { from: string; to: string }[]): Record<string, ConnectHandler> {
  return {
    'AuthService/Me': () => new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => ({ user }),
    'ServerService/ListServers': (body) => {
      const labels = (body as { labels?: Record<string, string> }).labels ?? {};
      return {
        servers: SERVERS.filter((s) =>
          Object.entries(labels).every(([k, v]) => (s.labels as Record<string, string>)[k] === v),
        ),
      };
    },
    'ServerService/GetServer': (body) => ({ server: SERVERS.find((s) => s.id === (body as { id: string }).id) }),
    'ServerService/ListEnrollTokens': () => ({ tokens: [] }),
    'MaintenanceService/ListMaintenance': () => ({ windows: [] }),
    'LogicalClusterService/ListClusters': () => ({ clusters: [] }),
    'MetricsService/GetLatest': () => ({ latest: LATEST }),
    'MetricsService/QueryRange': (body) => {
      const req = body as { from: string; to: string };
      ranges.push({ from: req.from, to: req.to });
      return {
        series: [
          series('cpu', 'percent', (i) => 10 + (i % 10)),
          series('mem_used', 'bytes', () => 2 * GIB),
          series('mem_total', 'bytes', () => 8 * GIB),
          series('net_rx', 'bytes_per_second', (i) => 1000 * i),
          series('net_tx', 'bytes_per_second', (i) => 500 * i),
          series('load1', 'load', () => 0.5),
          series('disk_used_percent{mountpoint=/}', 'percent', () => 97),
        ],
      };
    },
  };
}

async function login(page: Page): Promise<void> {
  await page.goto('/');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('Benutzername').fill('admin');
  await page.getByLabel('Passwort').fill('geheim');
  await page.getByRole('button', { name: 'Weiter' }).click();
  await page.getByLabel('Einmalcode').fill('123456');
  await page.getByRole('button', { name: 'Anmelden' }).click();
  await expect(page).toHaveURL(/\/servers$/);
}

test('login, live overview and detail with history', async ({ page }) => {
  const ranges: { from: string; to: string }[] = [];
  const watched: unknown[] = [];
  await mockConnect(page, {
    ...baseHandlers(ranges),
    'MetricsService/WatchLatest': (body) => {
      watched.push(body);
      return new ConnectStream(Object.entries(LATEST).map(([serverId, s]) => ({ serverId, sample: s })));
    },
  });

  await login(page);

  // Overview: live values per server from the stream.
  const web = page.getByRole('row', { name: /web-01/ });
  await expect(web.getByRole('meter', { name: 'CPU von web-01' })).toHaveAttribute('aria-valuenow', '42.5');
  await expect(web.getByRole('meter', { name: 'Disk von web-01' })).toHaveAttribute('aria-valuenow', '97');
  await expect(web.getByRole('meter', { name: 'RAM von web-01' })).toHaveAttribute('aria-valuenow', '25');
  await expect(web).toContainText('2 KiB/s');
  await expect(web).toContainText('0,52 · 0,40 · 0,31');
  await expect(web).toContainText('3 d 4 h');
  await expect(page.getByTestId('live-status')).toBeVisible();
  expect(watched[0]).toEqual({});

  // Sorting by CPU, highest first.
  await page.getByRole('button', { name: 'CPU' }).click();
  const names = page.locator('tbody tr td:nth-child(2)');
  await expect(names).toHaveText(['web-01', 'db-01']);
  await page.getByRole('button', { name: 'CPU' }).click();
  await expect(names).toHaveText(['db-01', 'web-01']);

  // Label filter.
  await page.getByLabel('Nach Labels filtern').fill('env=dev');
  await expect(page.getByRole('link', { name: 'web-01' })).toHaveCount(0);
  await expect(page.getByRole('link', { name: 'db-01' })).toBeVisible();
  await page.getByLabel('Nach Labels filtern').fill('');
  await page.getByRole('link', { name: 'web-01' }).click();

  // Detail: current values, filesystems, history charts and inventory.
  await expect(page).toHaveURL(/\/servers\/srv-1$/);
  await expect(page.getByRole('heading', { level: 1, name: 'web-01' })).toBeVisible();
  await expect(page.getByRole('heading', { name: 'Aktuelle Werte' })).toBeVisible();
  await expect(page.getByRole('meter', { name: 'CPU' })).toHaveAttribute('aria-valuenow', '42.5');
  await expect(page.getByRole('meter', { name: '/ von web-01' })).toHaveAttribute('aria-valuenow', '97');
  for (const title of ['CPU-Auslastung', 'Arbeitsspeicher', 'Belegung je Dateisystem', 'Netzwerk', 'Systemlast']) {
    await expect(page.getByRole('heading', { level: 3, name: title, exact: true })).toBeVisible();
  }
  await expect(page.getByRole('img', { name: /^CPU-Auslastung von/ })).toBeVisible();
  await expect(page.getByText('web-01.example')).toBeVisible();

  // Range selection: default one hour, then seven days.
  await expect.poll(() => ranges.length).toBeGreaterThan(0);
  const span = (r: { from: string; to: string }) => (Date.parse(r.to) - Date.parse(r.from)) / 1000;
  expect(span(ranges[0])).toBe(3600);
  await page.getByLabel('Zeitraum').selectOption({ label: 'Letzte 7 Tage' });
  await expect.poll(() => span(ranges[ranges.length - 1])).toBe(7 * 86400);
});

test('falls back to polling when streaming is not available', async ({ page }) => {
  await mockConnect(page, {
    ...baseHandlers([]),
    'MetricsService/WatchLatest': () => new ConnectStream([], { code: 'unimplemented', message: 'no streams' }),
  });
  await login(page);
  const web = page.getByRole('row', { name: /web-01/ });
  await expect(web.getByRole('meter', { name: 'CPU von web-01' })).toHaveAttribute('aria-valuenow', '42.5');
  await expect(page.getByTestId('live-status')).toContainText('Abfrage alle 15 s');
});

test('enroll waits for the new server and links to it', async ({ page }) => {
  const created: number[] = [];
  const names: string[] = [];
  const fresh = { ...server('srv-3', 'cache-01', { env: 'prod' }), status: 'SERVER_STATUS_ONLINE' };
  const base = baseHandlers([]);
  await mockConnect(page, {
    ...base,
    'MetricsService/WatchLatest': () => new ConnectStream(Object.entries(LATEST).map(([serverId, s]) => ({ serverId, sample: s }))),
    'ServerService/CreateEnrollToken': (body) => {
      created.push(Date.now());
      names.push((body as { name?: string }).name ?? '');
      return {
        token: 'tok-1',
        id: 'tok-id-1',
        expiresAt: new Date(Date.now() + 3_600_000).toISOString(),
        installCommand: 'curl -fsSL https://deck.example/install.sh | sh -s -- --token tok-1',
        releaseKeyFingerprint: 'sha256:5f1e9a',
        verifiedInstallCommand: VERIFIED_COMMAND,
      };
    },
    // The new token is open once created; the list reloads right after the creation.
    'ServerService/ListEnrollTokens': () => ({
      tokens: created.map(() => ({
        id: 'tok-id-1',
        name: 'cache-01',
        labels: {},
        createdBy: 'admin',
        createdAt: new Date().toISOString(),
        expiresAt: new Date(Date.now() + 3_600_000).toISOString(),
      })),
    }),
    // The agent registers about a second after the token was handed out.
    'ServerService/ListServers': () => ({
      servers: created.length > 0 && Date.now() - created[0] > 1000 ? [...SERVERS, fresh] : SERVERS,
    }),
    'ServerService/GetServer': (body) => ({
      server: [...SERVERS, fresh].find((s) => s.id === (body as { id: string }).id),
    }),
  });
  await login(page);

  await page.getByRole('button', { name: 'Server hinzufügen' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Name (optional)').fill('cache-01');
  await dialog.getByRole('button', { name: 'Installationsbefehl erzeugen' }).click();

  // Quick install first, the verified install with the release key fingerprint in a second tab.
  await expect(dialog.getByLabel('Installationsbefehl', { exact: true })).toHaveValue(/--token tok-1/);
  await dialog.getByRole('tab', { name: 'Geprüfte Installation' }).click();
  await expect(dialog.getByLabel('Fingerprint des Release-Keys')).toHaveValue('sha256:5f1e9a');
  await expect(dialog.getByLabel('Befehle für die geprüfte Installation')).toHaveValue(VERIFIED_COMMAND);
  await expect(dialog.getByRole('button', { name: 'Befehle kopieren' })).toBeVisible();
  await expect(dialog.getByTestId('enroll-no-release-key')).toHaveCount(0);
  await expect(page.getByTestId('enroll-tokens')).toContainText('cache-01');

  const status = dialog.getByTestId('enroll-registration');
  await expect(status).toHaveAttribute('aria-live', 'polite');
  await expect(status).toContainText('Warte auf Registrierung');
  await expect(status).toContainText('Server „cache-01“ hat sich registriert.', { timeout: 15_000 });
  await expect(status).toContainText('Online');

  expect(names).toEqual(['cache-01']);

  await status.getByRole('link', { name: 'Zum Server' }).click();
  await expect(page).toHaveURL(/\/servers\/srv-3$/);
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await expect(page.getByRole('heading', { level: 1, name: 'cache-01' })).toBeVisible();
});

test('enroll without a release key warns instead of offering the verified install', async ({ page }) => {
  await mockConnect(page, {
    ...baseHandlers([]),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'ServerService/CreateEnrollToken': () => ({
      token: 'tok-2',
      id: 'tok-id-2',
      expiresAt: new Date(Date.now() + 3_600_000).toISOString(),
      installCommand: 'curl -fsSL https://deck.example/install.sh | sh -s -- --token tok-2',
    }),
  });
  await login(page);
  await page.getByRole('button', { name: 'Server hinzufügen' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('button', { name: 'Installationsbefehl erzeugen' }).click();
  await expect(dialog.getByLabel('Installationsbefehl', { exact: true })).toHaveValue(/--token tok-2/);
  await expect(dialog.getByRole('tab')).toHaveCount(0);
  await expect(dialog.getByTestId('enroll-no-release-key')).toContainText('Im Panel ist kein Release-Key hinterlegt.');
});

test('an admin revokes an open enrollment token', async ({ page }) => {
  const revoked: unknown[] = [];
  const open = {
    id: 'tok-id-9',
    name: 'leaked-01',
    labels: { env: 'prod' },
    createdBy: 'ops',
    createdAt: new Date(Date.now() - 10 * 60_000).toISOString(),
    expiresAt: new Date(Date.now() + 45 * 60_000).toISOString(),
  };
  await mockConnect(page, {
    ...baseHandlers([]),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'ServerService/ListEnrollTokens': () => ({ tokens: revoked.length > 0 ? [] : [open] }),
    'ServerService/RevokeEnrollToken': (body) => {
      revoked.push(body);
      return {};
    },
  });
  await login(page);

  const panel = page.getByTestId('enroll-tokens');
  await expect(panel.getByRole('heading', { level: 2, name: 'Offene Registrierungstokens' })).toBeVisible();
  const row = panel.getByRole('row', { name: /leaked-01/ });
  await expect(row).toContainText('env=prod');
  await expect(row).toContainText('ops');
  await expect(row).toContainText('vor 10 Minuten');
  await expect(row).toContainText('in 45 Minuten');

  await row.getByRole('button', { name: 'Token für leaked-01 widerrufen' }).click();
  const confirm = page.getByRole('alertdialog').or(page.getByRole('dialog'));
  await expect(confirm).toContainText('Token für „leaked-01“ widerrufen?');
  await confirm.getByRole('button', { name: 'Token widerrufen' }).click();

  await expect(page.getByText('Token für „leaked-01“ widerrufen.')).toBeVisible();
  await expect(panel).toContainText('Keine offenen Tokens');
  expect(revoked).toEqual([{ id: 'tok-id-9' }]);
});

test('read-only users do not see the open enrollment tokens', async ({ page }) => {
  let listed = 0;
  await mockConnect(page, {
    ...baseHandlers([]),
    'AuthService/VerifyTotp': () => ({ user: { ...user, role: 'ROLE_READONLY' } }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'ServerService/ListEnrollTokens': () => {
      listed++;
      return { tokens: [] };
    },
  });
  await login(page);
  await expect(page.getByRole('row', { name: /web-01/ })).toBeVisible();
  await expect(page.getByTestId('enroll-tokens')).toHaveCount(0);
  expect(listed).toBe(0);
});

test('delete asks for a fresh second factor and repeats once', async ({ page }) => {
  const deletes: unknown[] = [];
  const verified: unknown[] = [];
  await mockConnect(page, {
    ...baseHandlers([]),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'AuthService/VerifyTotp': (body) => {
      verified.push(body);
      return verified.length === 2 && (body as { code: string }).code !== '222222'
        ? new ConnectFailure('unauthenticated', 'invalid code', 401)
        : { user };
    },
    'ServerService/DeleteServer': (body) => {
      deletes.push(body);
      return deletes.length === 1
        ? new ConnectFailure('permission_denied', 'fresh second factor required: verify your TOTP code again', 403)
        : {};
    },
  });
  await login(page);
  await page.getByRole('link', { name: 'web-01' }).click();
  await expect(page).toHaveURL(/\/servers\/srv-1$/);
  await page.getByRole('button', { name: 'Weitere Aktionen' }).click();
  await page.getByRole('menuitem', { name: 'Server löschen' }).click();
  const confirm = page.getByRole('alertdialog').or(page.getByRole('dialog'));
  await confirm.getByLabel('Tippe den Servernamen zur Bestätigung').fill('web-01');
  await confirm.getByRole('button', { name: 'Server löschen' }).click();

  const stepUp = page.getByRole('dialog', { name: 'Zweiten Faktor bestätigen' });
  await stepUp.getByLabel('Einmalcode').fill('111111');
  await stepUp.getByRole('button', { name: 'Bestätigen' }).click();
  await expect(stepUp).toContainText('Der Code ist falsch oder abgelaufen.');
  await stepUp.getByLabel('Einmalcode').fill('222222');
  await stepUp.getByRole('button', { name: 'Bestätigen' }).click();

  await expect(page).toHaveURL(/\/servers$/);
  expect(deletes).toEqual([
    { id: 'srv-1', confirmName: 'web-01' },
    { id: 'srv-1', confirmName: 'web-01' },
  ]);
});

test('warns about an overdue certificate and a wrong agent clock', async ({ page }) => {
  const day = 86_400_000;
  const troubled = {
    ...server('srv-1', 'web-01', { env: 'prod' }),
    certificate: {
      serial: '7f3a9c',
      issuedAt: new Date(Date.now() - 80 * day).toISOString(),
      notAfter: new Date(Date.now() + 10 * day).toISOString(),
      renewalDueAt: new Date(Date.now() - 20 * day).toISOString(),
    },
    clockOffsetMs: '-900000',
    actionsClockOk: false,
  };
  const healthy = {
    ...server('srv-2', 'db-01', { env: 'dev' }),
    certificate: {
      serial: '01ab',
      issuedAt: new Date(Date.now() - day).toISOString(),
      notAfter: new Date(Date.now() + 89 * day).toISOString(),
      renewalDueAt: new Date(Date.now() + 59 * day).toISOString(),
    },
    clockOffsetMs: '12',
    actionsClockOk: true,
  };
  const servers = [troubled, healthy];
  await mockConnect(page, {
    ...baseHandlers([]),
    'ServerService/ListServers': () => ({ servers }),
    'ServerService/GetServer': (body) => ({ server: servers.find((s) => s.id === (body as { id: string }).id) }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
  });

  await login(page);

  // Overview: only the affected row carries the certificate badge.
  await expect(page.getByRole('row', { name: /web-01/ })).toContainText('Zertifikat überfällig');
  await expect(page.getByRole('row', { name: /db-01/ })).not.toContainText('Zertifikat');

  // Detail: the clock danger comes before the certificate warning.
  await page.getByRole('link', { name: 'web-01' }).click();
  await expect(page).toHaveURL(/\/servers\/srv-1$/);
  const alerts = page.locator('z-alert');
  await expect(alerts).toHaveCount(2);
  await expect(alerts.nth(0)).toContainText('Signierte Aktionen werden abgelehnt');
  await expect(alerts.nth(0)).toContainText('geht 15 min nach');
  await expect(alerts.nth(1)).toContainText('Zertifikatserneuerung überfällig');
  await expect(alerts.nth(1)).toContainText('--force');
  await expect(page.getByRole('heading', { name: 'Agent-Zertifikat' })).toBeVisible();
  await expect(page.getByText('7f3a9c')).toBeVisible();

  // The healthy server shows its certificate without alerts.
  await page.goBack();
  await page.getByRole('link', { name: 'db-01' }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'db-01' })).toBeVisible();
  await expect(page.getByText('01ab')).toBeVisible();
  await expect(page.locator('z-alert')).toHaveCount(0);
});
