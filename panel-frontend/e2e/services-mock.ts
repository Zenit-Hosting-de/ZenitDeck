import { expect, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the "Dienste" e2e tests (ServiceUnitService),
 * on top of the generic Connect mock in connect-mock.ts. Messages are in the
 * proto3 JSON form (enums as names, 64-bit integers as strings).
 */

export const USER = { id: 'u1', username: 'admin', displayName: 'Ada Admin', role: 'ROLE_ADMIN' };

export const SERVER = {
  id: 'srv-1',
  name: 'web-01',
  status: 'SERVER_STATUS_ONLINE',
  labels: { env: 'prod' },
  agentVersion: '0.1.0',
  lastSeenAt: new Date().toISOString(),
  createdAt: '2026-12-01T08:00:00Z',
  capabilities: { services: true },
};

/** A unit as ListUnits returns it. */
export function unit(name: string, activeState: string, subState: string, unitFileState: string, description: string) {
  return {
    name,
    description,
    loadState: 'loaded',
    activeState,
    subState,
    unitFileState,
    mainPid: activeState === 'active' ? 812 : 0,
    since: new Date(Date.now() - 2 * 3600_000).toISOString(),
  };
}

export type MockUnit = ReturnType<typeof unit>;

/** A journal entry `n` seconds after `base`. */
export function entry(n: number, message: string, priority = 6, unitName = 'nginx.service', base = Date.now() - 600_000) {
  return {
    time: new Date(base + n * 1000).toISOString(),
    priority,
    unit: unitName,
    identifier: unitName.replace(/\.service$/, ''),
    message,
    pid: '812',
    cursor: `cursor-${n}`,
  };
}

/** Requests the services handlers received, for assertions. */
export interface ServicesCalls {
  control: { unit: string; op: string }[];
  queries: Record<string, unknown>[];
  follows: Record<string, unknown>[];
  lists: number;
}

/** Options of {@link servicesHandlers}. */
export interface ServicesMockOptions {
  units: MockUnit[];
  /** Answer of ControlUnit; default: success with an updated state. */
  control?: (unitName: string, op: string) => unknown;
  /** Messages of each FollowJournal call; the stream ends after them. */
  follow?: (call: number) => ConnectStream | ConnectFailure;
  /** Capabilities GetServer reports; default: those of {@link SERVER}. */
  capabilities?: Record<string, unknown>;
}

const STATE_AFTER: Record<string, Partial<MockUnit>> = {
  UNIT_OPERATION_START: { activeState: 'active', subState: 'running' },
  UNIT_OPERATION_STOP: { activeState: 'inactive', subState: 'dead' },
  UNIT_OPERATION_RESTART: { activeState: 'active', subState: 'running' },
  UNIT_OPERATION_RELOAD: { activeState: 'active', subState: 'running' },
  UNIT_OPERATION_ENABLE: { unitFileState: 'enabled' },
  UNIT_OPERATION_DISABLE: { unitFileState: 'disabled' },
};

/** Handlers for auth, the server and ServiceUnitService. */
export function servicesHandlers(options: ServicesMockOptions, calls: ServicesCalls): Record<string, ConnectHandler> {
  const units = options.units.map((u) => ({ ...u }));
  let followCalls = 0;
  // Stateful session, so that page.goto() after the login keeps the user signed in.
  let signedIn = false;
  return {
    'AuthService/Me': () => (signedIn ? { user: USER } : new ConnectFailure('unauthenticated', 'no session', 401)),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      signedIn = true;
      return { user: USER };
    },
    'ServerService/ListServers': () => ({ servers: [SERVER] }),
    'ServerService/GetServer': () => ({
      server: options.capabilities ? { ...SERVER, capabilities: options.capabilities } : SERVER,
    }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'ServiceUnitService/ListUnits': () => {
      calls.lists++;
      return { units };
    },
    'ServiceUnitService/GetUnit': (body) => {
      const name = (body as { unit: string }).unit;
      const found = units.find((u) => u.name === name);
      return found
        ? { unit: { ...found, memoryBytes: String(12 * 1024 * 1024), cpuNsec: '1500000000', restarts: 2 } }
        : new ConnectFailure('not_found', 'no such unit', 404);
    },
    'ServiceUnitService/ControlUnit': (body) => {
      const req = body as { unit: string; op: string };
      calls.control.push({ unit: req.unit, op: req.op });
      if (options.control) {
        return options.control(req.unit, req.op);
      }
      const found = units.find((u) => u.name === req.unit);
      if (!found) {
        return new ConnectFailure('not_found', 'no such unit', 404);
      }
      Object.assign(found, STATE_AFTER[req.op] ?? {});
      return { unit: found };
    },
    'ServiceUnitService/QueryJournal': (body) => {
      const req = body as Record<string, unknown>;
      calls.queries.push(req);
      const unitName = (req['unit'] as string | undefined) ?? '';
      if (req['until']) {
        return { entries: [entry(-2, 'older line 1', 6, unitName), entry(-1, 'older line 2', 6, unitName)], nextCursor: 'cursor--1' };
      }
      return {
        entries: [
          entry(1, 'Starting nginx', 6, unitName),
          entry(2, 'worker process crashed', 3, unitName),
          entry(3, 'config reloaded', 5, unitName),
        ],
        nextCursor: 'cursor-3',
        truncated: true,
      };
    },
    'ServiceUnitService/FollowJournal': (body) => {
      calls.follows.push(body as Record<string, unknown>);
      followCalls++;
      return options.follow ? options.follow(followCalls) : new ConnectStream([]);
    },
  };
}

/** Logs in through the mocked two-step login and lands on the server overview. */
export async function login(page: Page): Promise<void> {
  await page.goto('/');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('Benutzername').fill('admin');
  await page.getByLabel('Passwort').fill('geheim');
  await page.getByRole('button', { name: 'Weiter' }).click();
  await page.getByLabel('Einmalcode').fill('123456');
  await page.getByRole('button', { name: 'Anmelden' }).click();
  await expect(page).toHaveURL(/\/servers$/);
}
