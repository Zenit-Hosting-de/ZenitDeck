import { NBSP } from '../../core/format';
import { toSampleView } from '../../core/metrics/sample-view';
import { TEXTE } from '../../i18n/texte';
import { testSample } from '../../testing/fixtures';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { testServer } from '../../testing/fixtures';
import { liveItems, withFreshState } from './server-detail-view';

const M = TEXTE.detail.metrik;

describe('liveItems', () => {
  it('builds the current values', () => {
    const items = liveItems(toSampleView(testSample(), new Date('2026-12-07T12:00:00Z'), 60_000), 'de-DE');
    const byLabel = new Map(items.map((i) => [i.label, i]));
    expect(byLabel.get(M.cpu)).toMatchObject({ value: '42,5', unit: '%', percent: 42.5 });
    expect(byLabel.get(M.ram)).toMatchObject({
      value: `2${NBSP}GiB`,
      unit: `/ 8${NBSP}GiB`,
      percent: 25,
      sub: M.prozent(`25${NBSP}%`),
    });
    expect(byLabel.get(M.swap)).toMatchObject({ value: M.keinSwap, percent: null });
    expect(byLabel.get(M.disk)).toMatchObject({ value: '90', percent: 90, sub: '/var' });
    expect(byLabel.get(M.netzEin)?.value).toBe(`2${NBSP}KiB/s`);
    expect(byLabel.get(M.laufzeit)?.value).toBe(`3${NBSP}d 4${NBSP}h`);
    expect(byLabel.get(M.prozesse)?.value).toBe('123');
    expect(byLabel.get(M.prozesse)?.sub).toMatch(/^Stand /);
  });

  it('handles swap and missing disks', () => {
    const sample = testSample(undefined, { swapTotalBytes: 1024n, swapUsedBytes: 512n, disks: [] });
    const items = liveItems(toSampleView(sample, new Date('2026-12-07T12:00:00Z'), 60_000), 'de-DE');
    const byLabel = new Map(items.map((i) => [i.label, i]));
    expect(byLabel.get(M.swap)).toMatchObject({ percent: 50, value: `512${NBSP}B` });
    expect(byLabel.get(M.disk)).toMatchObject({ value: TEXTE.server.unbekannt, percent: null });
  });
});

describe('withFreshState', () => {
  const loaded = testServer({ id: 's1', status: ServerStatus.ONLINE, agentVersion: '1.0.0', labels: { env: 'prod' } });
  const cases: { name: string; fresh: ReturnType<typeof testServer> | undefined; status: ServerStatus; version: string }[] = [
    { name: 'no refresh yet keeps the loaded state', fresh: undefined, status: ServerStatus.ONLINE, version: '1.0.0' },
    {
      name: 'a refresh of the same server updates the state',
      fresh: testServer({ id: 's1', status: ServerStatus.OFFLINE, agentVersion: '1.1.0', labels: { env: 'test' } }),
      status: ServerStatus.OFFLINE,
      version: '1.1.0',
    },
    {
      name: 'a refresh of another server is ignored',
      fresh: testServer({ id: 's2', status: ServerStatus.OFFLINE }),
      status: ServerStatus.ONLINE,
      version: '1.0.0',
    },
  ];
  for (const c of cases) {
    it(c.name, () => {
      const merged = withFreshState(loaded, c.fresh);
      expect(merged.status).toBe(c.status);
      expect(merged.agentVersion).toBe(c.version);
      // Labels always come from the loaded server (label editor).
      expect(merged.labels).toEqual({ env: 'prod' });
    });
  }
});
