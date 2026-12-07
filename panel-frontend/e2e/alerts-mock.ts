import { expect, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the "Alarme" e2e tests (AlertService), on top
 * of the generic Connect mock in connect-mock.ts. Messages are in the proto3
 * JSON form (enums as names, timestamps as RFC 3339 strings, oneofs as the
 * name of the set field). The handlers are stateful: changes (acknowledge,
 * silence, rule and channel CRUD) show up in later list calls, so the
 * reconnects of the live feed see a consistent picture.
 */

export type MockRole = 'ROLE_READONLY' | 'ROLE_OPERATOR' | 'ROLE_ADMIN';

export const SERVERS = [
  { id: 'srv-1', name: 'web-01', status: 'SERVER_STATUS_ONLINE', labels: { env: 'prod' } },
  {
    id: 'srv-2',
    name: 'db-01',
    status: 'SERVER_STATUS_ONLINE',
    labels: { env: 'prod', role: 'db' },
  },
];

const minutesAgo = (m: number) => new Date(Date.now() - m * 60_000).toISOString();
const minutesAhead = (m: number) => new Date(Date.now() + m * 60_000).toISOString();

export type MockAlert = Record<string, unknown> & { id: string; state: string };

/** A firing alert. */
export function alert(id: string, overrides: Record<string, unknown> = {}): MockAlert {
  return {
    id,
    ruleId: 'r-cpu',
    ruleName: 'CPU hoch',
    serverId: 'srv-1',
    serverName: 'web-01',
    state: 'ALERT_STATE_FIRING',
    severity: 'ALERT_SEVERITY_CRITICAL',
    fingerprint: `r-cpu/${id}`,
    value: 97.5,
    startedAt: minutesAgo(12),
    firingAt: minutesAgo(10),
    ...overrides,
  };
}

export const RULES = [
  {
    id: 'r-cpu',
    name: 'CPU hoch',
    scope: { allServers: true },
    condition: {
      metric: {
        metric: 'ALERT_METRIC_CPU',
        operator: 'ALERT_OPERATOR_GT',
        threshold: 90,
        forSeconds: 300,
      },
    },
    severity: 'ALERT_SEVERITY_CRITICAL',
    channelIds: ['ch-mail'],
    repeatIntervalSeconds: 3600,
    enabled: true,
    sendResolved: true,
  },
  {
    id: 'r-disk',
    name: 'Platte voll',
    scope: { labels: { match: { role: 'db' } } },
    condition: {
      metric: {
        metric: 'ALERT_METRIC_DISK_USED_PERCENT',
        operator: 'ALERT_OPERATOR_GT',
        threshold: 90,
        mountpoint: '/var',
      },
    },
    severity: 'ALERT_SEVERITY_WARNING',
    channelIds: [],
    enabled: true,
  },
];

export const CHANNELS = [
  {
    id: 'ch-mail',
    name: 'Ops-Mail',
    kind: 'ALERT_CHANNEL_KIND_SMTP',
    enabled: true,
    smtp: {
      host: 'mail.example.org',
      port: 587,
      security: 'ALERT_SMTP_SECURITY_STARTTLS',
      username: 'zenitdeck',
      hasPassword: true,
      from: 'zenitdeck@example.org',
      to: ['ops@example.org'],
    },
  },
  {
    id: 'ch-discord',
    name: 'Discord #alerts',
    kind: 'ALERT_CHANNEL_KIND_DISCORD',
    enabled: true,
    discord: { hasWebhookUrl: true },
  },
];

/** Requests the alert handlers received, for assertions. */
export interface AlertCalls {
  acks: Record<string, unknown>[];
  silences: Record<string, unknown>[];
  deletedSilences: string[];
  createdRules: Record<string, unknown>[];
  updatedChannels: Record<string, unknown>[];
  tests: string[];
  watches: number;
}

export function newCalls(): AlertCalls {
  return {
    acks: [],
    silences: [],
    deletedSilences: [],
    createdRules: [],
    updatedChannels: [],
    tests: [],
    watches: 0,
  };
}

/** Options of {@link alertHandlers}. */
export interface AlertMockOptions {
  role: MockRole;
  /** Open alerts of the first snapshot. */
  firing?: MockAlert[];
  resolved?: MockAlert[];
  /**
   * Events of the n-th WatchAlerts call (1-based). Firing/resolved events are
   * also applied to the mock state. Default: an empty stream.
   */
  watch?: (call: number) => { type: string; alert: MockAlert }[];
  /** Answer of TestChannel. */
  testResult?: { ok: boolean; error?: string };
}

/** Handlers for auth, servers and AlertService. */
export function alertHandlers(
  options: AlertMockOptions,
  calls: AlertCalls,
): Record<string, ConnectHandler> {
  const user = { id: 'u1', username: 'ada', displayName: 'Ada', role: options.role };
  let signedIn = false;
  let firing = [
    ...(options.firing ?? [
      alert('a1'),
      alert('a2', {
        serverId: 'srv-2',
        serverName: 'db-01',
        severity: 'ALERT_SEVERITY_WARNING',
        ruleId: 'r-disk',
        ruleName: 'Platte voll',
        value: 93,
        details: { mountpoint: '/var' },
      }),
    ]),
  ];
  let resolved = [
    ...(options.resolved ?? [
      alert('r1', { state: 'ALERT_STATE_RESOLVED', resolvedAt: minutesAgo(45), value: 91 }),
    ]),
  ];
  let silences: Record<string, unknown>[] = [];
  const rules = RULES.map((r) => ({ ...r }));
  const channels = CHANNELS.map((c) => ({ ...c }));
  let watchCalls = 0;

  const forbidden = (min: MockRole) => {
    const order: MockRole[] = ['ROLE_READONLY', 'ROLE_OPERATOR', 'ROLE_ADMIN'];
    return order.indexOf(options.role) < order.indexOf(min)
      ? new ConnectFailure('permission_denied', 'role too low', 403)
      : undefined;
  };

  return {
    'AuthService/Me': () =>
      signedIn ? { user } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      signedIn = true;
      return { user };
    },
    'ServerService/ListServers': () => ({ servers: SERVERS }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),

    'AlertService/ListAlerts': (body) => {
      const states = ((body as { states?: string[] }).states ?? []) as string[];
      return { alerts: states.includes('ALERT_STATE_RESOLVED') ? resolved : firing };
    },
    'AlertService/WatchAlerts': () => {
      watchCalls++;
      calls.watches = watchCalls;
      const events = options.watch?.(watchCalls) ?? [];
      for (const event of events) {
        if (event.type === 'ALERT_EVENT_TYPE_FIRING') {
          firing = [...firing.filter((a) => a.id !== event.alert.id), event.alert];
        } else if (event.type === 'ALERT_EVENT_TYPE_RESOLVED') {
          firing = firing.filter((a) => a.id !== event.alert.id);
          resolved = [event.alert, ...resolved];
        }
      }
      return new ConnectStream(events.map((e) => ({ ...e, time: new Date().toISOString() })));
    },
    'AlertService/AcknowledgeAlert': (body) => {
      const req = body as { alertId: string; comment?: string };
      calls.acks.push(req);
      const denied = forbidden('ROLE_OPERATOR');
      if (denied) {
        return denied;
      }
      const found = firing.find((a) => a.id === req.alertId);
      if (!found) {
        return new ConnectFailure('not_found', 'no such alert', 404);
      }
      Object.assign(found, {
        acknowledgedBy: 'ada',
        acknowledgedAt: new Date().toISOString(),
        acknowledgeComment: req.comment ?? '',
      });
      return { alert: found };
    },
    'AlertService/SilenceAlerts': (body) => {
      const req = body as Record<string, string>;
      calls.silences.push(req);
      const denied = forbidden('ROLE_OPERATOR');
      if (denied) {
        return denied;
      }
      const silence = {
        id: `s${silences.length + 1}`,
        ruleId: req['ruleId'] ?? '',
        serverId: req['serverId'] ?? '',
        startsAt: minutesAgo(0),
        endsAt: req['until'],
        comment: req['comment'] ?? '',
        createdBy: 'ada',
      };
      silences = [...silences, silence];
      return { silence };
    },
    'AlertService/ListSilences': () => ({ silences }),
    'AlertService/DeleteSilence': (body) => {
      const id = (body as { id: string }).id;
      calls.deletedSilences.push(id);
      silences = silences.filter((s) => s['id'] !== id);
      return {};
    },
    'AlertService/ListRules': () => ({ rules }),
    'AlertService/CreateRule': (body) => {
      const rule = (body as { rule: Record<string, unknown> }).rule;
      calls.createdRules.push(rule);
      const denied = forbidden('ROLE_ADMIN');
      if (denied) {
        return denied;
      }
      const created = { ...rule, id: `r-${rules.length + 1}` };
      rules.push(created as (typeof rules)[number]);
      return { rule: created };
    },
    'AlertService/ListChannels': () => ({ channels }),
    'AlertService/UpdateChannel': (body) => {
      const channel = (body as { channel: Record<string, unknown> }).channel;
      calls.updatedChannels.push(channel);
      const denied = forbidden('ROLE_ADMIN');
      if (denied) {
        return denied;
      }
      const index = channels.findIndex((c) => c.id === channel['id']);
      const smtp = channel['smtp'] as Record<string, unknown> | undefined;
      const stored = { ...channel, kind: channels[index]?.kind } as (typeof channels)[number];
      if (smtp) {
        // The panel never returns secrets, only whether one is stored.
        const rest = { ...smtp };
        delete rest['password'];
        stored.smtp = { ...(rest as (typeof CHANNELS)[0]['smtp']), hasPassword: true };
      }
      channels[index] = stored;
      return { channel: stored };
    },
    'AlertService/TestChannel': (body) => {
      const id = (body as { channelId: string }).channelId;
      calls.tests.push(id);
      return options.testResult ?? { ok: true };
    },
  };
}

/** Logs in through the mocked two-step login. */
export async function login(page: Page): Promise<void> {
  await page.goto('/');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('Benutzername').fill('ada');
  await page.getByLabel('Passwort').fill('geheim');
  await page.getByRole('button', { name: 'Weiter' }).click();
  await page.getByLabel('Einmalcode').fill('123456');
  await page.getByRole('button', { name: 'Anmelden' }).click();
  await expect(page).toHaveURL(/\/servers$/);
}

export { minutesAhead };
