import type { MetricSample } from '../../../gen/zenitdeck/agent/v1/metrics_pb';
import { toDate } from '../format';

/** Time of a sample in milliseconds since the epoch; 0 when it has none. */
export function sampleTime(sample: MetricSample): number {
  return toDate(sample.time)?.getTime() ?? 0;
}

/** Used share of `used` in `total`, in percent; `null` when `total` is unknown. */
export function percentOf(used: bigint, total: bigint): number | null {
  if (total <= 0n) {
    return null;
  }
  return (Number(used) / Number(total)) * 100;
}

/** Filesystem with the highest usage of a sample. */
export interface FullestDisk {
  readonly mountpoint: string;
  readonly percent: number;
  readonly usedBytes: bigint;
  readonly totalBytes: bigint;
}

/** One mounted filesystem with its usage. */
export interface DiskView extends FullestDisk {
  readonly device: string;
  readonly fstype: string;
}

/** The values of a sample the panel shows, derived once. */
export interface SampleView {
  readonly time: Date | undefined;
  /** True when the sample is older than the configured limit. */
  readonly stale: boolean;
  readonly cpuPercent: number;
  readonly memPercent: number | null;
  readonly memUsedBytes: bigint;
  readonly memTotalBytes: bigint;
  readonly swapPercent: number | null;
  readonly swapUsedBytes: bigint;
  readonly swapTotalBytes: bigint;
  /** Fullest filesystem, `undefined` when the agent reported none. */
  readonly disk: FullestDisk | undefined;
  readonly disks: readonly DiskView[];
  /** Sum over all reported interfaces, in bytes per second. */
  readonly netRx: number;
  readonly netTx: number;
  readonly load1: number;
  readonly load5: number;
  readonly load15: number;
  readonly uptimeSeconds: number;
  readonly processCount: number;
}

/** Derives the displayed values of `sample`; `now` and `staleAfterMs` decide about {@link SampleView.stale}. */
export function toSampleView(sample: MetricSample, now: Date, staleAfterMs: number): SampleView {
  const time = toDate(sample.time);
  const disks: DiskView[] = sample.disks
    .filter((d) => d.totalBytes > 0n)
    .map((d) => ({
      mountpoint: d.mountpoint,
      device: d.device,
      fstype: d.fstype,
      usedBytes: d.usedBytes,
      totalBytes: d.totalBytes,
      percent: percentOf(d.usedBytes, d.totalBytes) ?? 0,
    }));
  const disk = disks.reduce<DiskView | undefined>(
    (max, d) => (!max || d.percent > max.percent ? d : max),
    undefined,
  );
  return {
    time,
    stale: !time || now.getTime() - time.getTime() > staleAfterMs,
    cpuPercent: sample.cpuPercent,
    memPercent: percentOf(sample.memUsedBytes, sample.memTotalBytes),
    memUsedBytes: sample.memUsedBytes,
    memTotalBytes: sample.memTotalBytes,
    swapPercent: percentOf(sample.swapUsedBytes, sample.swapTotalBytes),
    swapUsedBytes: sample.swapUsedBytes,
    swapTotalBytes: sample.swapTotalBytes,
    disk,
    disks: [...disks].sort((a, b) => a.mountpoint.localeCompare(b.mountpoint)),
    netRx: sample.net.reduce((sum, n) => sum + n.rxBytesPerSec, 0),
    netTx: sample.net.reduce((sum, n) => sum + n.txBytesPerSec, 0),
    load1: sample.load1,
    load5: sample.load5,
    load15: sample.load15,
    uptimeSeconds: Number(sample.uptimeSeconds),
    processCount: sample.processCount,
  };
}
