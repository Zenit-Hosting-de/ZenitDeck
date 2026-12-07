import { create } from '@bufbuild/protobuf';
import { DiskUsageSchema } from '../../../gen/zenitdeck/agent/v1/metrics_pb';
import { testSample } from '../../testing/fixtures';
import { percentOf, sampleTime, toSampleView } from './sample-view';

const NOW = new Date('2026-12-07T12:00:00Z');

describe('sample view', () => {
  it.each([
    { used: 1n, total: 4n, want: 25 },
    { used: 0n, total: 4n, want: 0 },
    { used: 4n, total: 0n, want: null },
  ])('percentOf($used, $total) = $want', ({ used, total, want }) => {
    expect(percentOf(used, total)).toBe(want);
  });

  it('derives usage, the fullest disk and network sums', () => {
    const v = toSampleView(testSample(), NOW, 60_000);
    expect(v).toMatchObject({
      stale: false,
      cpuPercent: 42.5,
      memPercent: 25,
      swapPercent: null,
      netRx: 2048,
      netTx: 512,
      uptimeSeconds: 3 * 86400 + 4 * 3600,
      processCount: 123,
    });
    expect(v.disk).toMatchObject({ mountpoint: '/var', percent: 90 });
    expect(v.disks.map((d) => d.mountpoint)).toEqual(['/', '/var']);
  });

  it.each([
    { name: 'fresh', time: new Date('2026-12-07T11:59:30Z'), want: false },
    { name: 'old', time: new Date('2026-12-07T11:50:00Z'), want: true },
  ])('marks $name samples', ({ time, want }) => {
    expect(toSampleView(testSample(time), NOW, 60_000).stale).toBe(want);
  });

  it('ignores filesystems without size and handles no disks', () => {
    const v = toSampleView(
      testSample(undefined, { disks: [create(DiskUsageSchema, { mountpoint: '/proc', totalBytes: 0n })] }),
      NOW,
      60_000,
    );
    expect(v.disk).toBeUndefined();
    expect(v.disks).toEqual([]);
  });

  it('reads the sample time', () => {
    expect(sampleTime(testSample(NOW))).toBe(NOW.getTime());
    expect(sampleTime(testSample(undefined, { time: undefined }))).toBe(0);
  });
});
