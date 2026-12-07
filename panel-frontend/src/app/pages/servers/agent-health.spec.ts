import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { ServerCertificateSchema, ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { NBSP, formatDateTime, formatRelative } from '../../core/format';
import type { AgentHealthSettings } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { testServer } from '../../testing/fixtures';
import {
  certBadge,
  certState,
  certView,
  clockView,
  formatOffset,
  healthAlerts,
  type CertState,
} from './agent-health';

const Z = TEXTE.agentZustand;
const NOW = new Date('2026-12-07T12:00:00Z');
const HOUR = 3_600_000;
const SETTINGS: AgentHealthSettings = { certRenewalGraceMs: 24 * HOUR, clockSkewWarnMs: 30_000 };

/** A server whose certificate expires and is due for renewal at the given offsets from NOW. */
function serverWithCert(notAfterMs: number, dueMs: number | undefined) {
  return testServer({
    certificate: create(ServerCertificateSchema, {
      serial: '3f2a',
      issuedAt: timestampFromDate(new Date(NOW.getTime() - 60 * 24 * HOUR)),
      notAfter: timestampFromDate(new Date(NOW.getTime() + notAfterMs)),
      renewalDueAt:
        dueMs === undefined ? undefined : timestampFromDate(new Date(NOW.getTime() + dueMs)),
    }),
  });
}

describe('certificate state', () => {
  const cases: {
    name: string;
    server: ReturnType<typeof testServer>;
    state: CertState;
    alert: 'warning' | 'danger' | undefined;
    badge: string | undefined;
  }[] = [
    {
      name: 'no certificate',
      server: testServer(),
      state: 'none',
      alert: undefined,
      badge: undefined,
    },
    {
      name: 'certificate without expiry counts as none',
      server: testServer({ certificate: create(ServerCertificateSchema, { serial: '01' }) }),
      state: 'none',
      alert: undefined,
      badge: undefined,
    },
    {
      name: 'renewal not yet due',
      server: serverWithCert(30 * 24 * HOUR, 5 * 24 * HOUR),
      state: 'ok',
      alert: undefined,
      badge: undefined,
    },
    {
      name: 'renewal due but within the grace period',
      server: serverWithCert(30 * 24 * HOUR, -23 * HOUR),
      state: 'ok',
      alert: undefined,
      badge: undefined,
    },
    {
      name: 'renewal overdue after the grace period',
      server: serverWithCert(10 * 24 * HOUR, -25 * HOUR),
      state: 'overdue',
      alert: 'warning',
      badge: Z.badge.overdue,
    },
    {
      name: 'expiry without known due date',
      server: serverWithCert(10 * 24 * HOUR, undefined),
      state: 'ok',
      alert: undefined,
      badge: undefined,
    },
    {
      name: 'expired',
      server: serverWithCert(-1, -40 * 24 * HOUR),
      state: 'expired',
      alert: 'danger',
      badge: Z.badge.expired,
    },
  ];
  for (const c of cases) {
    it(c.name, () => {
      expect(certState(c.server, NOW, SETTINGS)).toBe(c.state);
      const view = certView(c.server, NOW, 'de-DE', SETTINGS);
      expect(view.state).toBe(c.state);
      expect(view.alert?.status).toBe(c.alert);
      expect(certBadge(c.server, NOW, SETTINGS)?.text).toBe(c.badge);
    });
  }

  it('lists the certificate facts', () => {
    const view = certView(serverWithCert(30 * 24 * HOUR, 5 * 24 * HOUR), NOW, 'de-DE', SETTINGS);
    const byTerm = new Map(view.items.map((i) => [i.term, i]));
    expect(byTerm.get(Z.felder.zustand)?.value).toBe(Z.zertifikat.ok);
    expect(byTerm.get(Z.felder.seriennummer)).toMatchObject({ value: '3f2a', mono: true });
    const notAfter = new Date(NOW.getTime() + 30 * 24 * HOUR);
    expect(byTerm.get(Z.felder.gueltigBis)).toMatchObject({
      value: formatDateTime(notAfter, 'de-DE'),
      note: formatRelative(notAfter, NOW, 'de-DE'),
    });
    expect(byTerm.get(Z.felder.erneuerungFaellig)?.note).toBe('in 5 Tagen');
    expect(byTerm.get(Z.felder.ausgestellt)?.note).toBe('vor 2 Monaten');
  });

  it('honours the configured grace period', () => {
    const server = serverWithCert(10 * 24 * HOUR, -2 * HOUR);
    expect(certState(server, NOW, SETTINGS)).toBe('ok');
    expect(certState(server, NOW, { ...SETTINGS, certRenewalGraceMs: HOUR })).toBe('overdue');
  });

  it('names the expiry and the re-enrollment in the overdue alert', () => {
    const view = certView(serverWithCert(10 * 24 * HOUR, -25 * HOUR), NOW, 'de-DE', SETTINGS);
    expect(view.alert?.title).toBe(Z.ueberfaelligTitel);
    expect(view.alert?.text).toContain(
      formatDateTime(new Date(NOW.getTime() + 10 * 24 * HOUR), 'de-DE'),
    );
    expect(view.alert?.text).toContain('--force');
  });
});

describe('formatOffset', () => {
  it.each([
    { ms: 0, want: `0${NBSP}ms` },
    { ms: -850, want: `850${NBSP}ms` },
    { ms: 45_210, want: `45,2${NBSP}s` },
    { ms: -180_000, want: `3${NBSP}min` },
    { ms: 2 * HOUR + 60_000, want: `2${NBSP}h 1${NBSP}min` },
  ])('$ms ms', ({ ms, want }) => {
    expect(formatOffset(ms, 'de-DE')).toBe(want);
  });
});

describe('clock view', () => {
  const cases: {
    name: string;
    status: ServerStatus;
    offset: bigint | undefined;
    ok: boolean;
    alert: 'warning' | 'danger' | undefined;
    value: string | undefined;
  }[] = [
    {
      name: 'offline server shows nothing',
      status: ServerStatus.OFFLINE,
      offset: 90_000n,
      ok: false,
      alert: undefined,
      value: undefined,
    },
    {
      name: 'online without offset shows nothing',
      status: ServerStatus.ONLINE,
      offset: undefined,
      ok: true,
      alert: undefined,
      value: undefined,
    },
    {
      name: 'in sync',
      status: ServerStatus.ONLINE,
      offset: 0n,
      ok: true,
      alert: undefined,
      value: Z.uhrSynchron,
    },
    {
      name: 'small offset below the threshold',
      status: ServerStatus.ONLINE,
      offset: 1_200n,
      ok: true,
      alert: undefined,
      value: Z.uhrAbweichung(`1,2${NBSP}s`, true),
    },
    {
      name: 'offset exactly at the threshold',
      status: ServerStatus.ONLINE,
      offset: -30_000n,
      ok: true,
      alert: undefined,
      value: Z.uhrAbweichung(`30${NBSP}s`, false),
    },
    {
      name: 'offset above the threshold warns',
      status: ServerStatus.ONLINE,
      offset: -45_000n,
      ok: true,
      alert: 'warning',
      value: Z.uhrAbweichung(`45${NBSP}s`, false),
    },
    {
      name: 'refused actions are a danger',
      status: ServerStatus.ONLINE,
      offset: 900_000n,
      ok: false,
      alert: 'danger',
      value: Z.uhrAbweichung(`15${NBSP}min`, true),
    },
    {
      name: 'refused actions are a danger even with a small offset',
      status: ServerStatus.ONLINE,
      offset: 10n,
      ok: false,
      alert: 'danger',
      value: Z.uhrAbweichung(`10${NBSP}ms`, true),
    },
  ];
  for (const c of cases) {
    it(c.name, () => {
      const server = testServer({
        status: c.status,
        clockOffsetMs: c.offset,
        actionsClockOk: c.ok,
      });
      const view = clockView(server, 'de-DE', SETTINGS);
      expect(view.alert?.status).toBe(c.alert);
      expect(view.items[0]?.value).toBe(c.value);
      if (c.alert === 'danger') {
        expect(view.alert?.title).toBe(Z.uhrGesperrtTitel);
        expect(view.items[0]?.note).toBe(Z.aktionenGesperrt);
      }
    });
  }
});

describe('healthAlerts', () => {
  const overdue = certView(serverWithCert(10 * 24 * HOUR, -25 * HOUR), NOW, 'de-DE', SETTINGS);
  const expired = certView(serverWithCert(-1, -40 * 24 * HOUR), NOW, 'de-DE', SETTINGS);
  const fine = certView(serverWithCert(30 * 24 * HOUR, 5 * 24 * HOUR), NOW, 'de-DE', SETTINGS);
  const clock = (offset: bigint, ok: boolean) =>
    clockView(testServer({ clockOffsetMs: offset, actionsClockOk: ok }), 'de-DE', SETTINGS);

  it.each([
    { name: 'nothing to report', cert: fine, clk: clock(0n, true), want: [] },
    {
      name: 'only the certificate',
      cert: overdue,
      clk: clock(0n, true),
      want: [Z.ueberfaelligTitel],
    },
    { name: 'only the clock', cert: fine, clk: clock(60_000n, true), want: [Z.uhrWarnungTitel] },
    {
      name: 'danger before warning',
      cert: overdue,
      clk: clock(900_000n, false),
      want: [Z.uhrGesperrtTitel, Z.ueberfaelligTitel],
    },
    {
      name: 'expired certificate before a clock warning',
      cert: expired,
      clk: clock(60_000n, true),
      want: [Z.abgelaufenTitel, Z.uhrWarnungTitel],
    },
  ])('$name', ({ cert, clk, want }) => {
    expect(healthAlerts(cert, clk).map((a) => a.title)).toEqual(want);
  });
});
