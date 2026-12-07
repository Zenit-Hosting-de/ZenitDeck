import type { ZSpecItem } from 'zenit-ui';
import type { Capabilities, Inventory } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import {
  formatBytes,
  formatDateTime,
  formatDuration,
  formatLoad,
  formatPercent,
  formatRate,
  formatRelative,
  toDate,
} from '../../core/format';
import type { SampleView } from '../../core/metrics/sample-view';
import { TEXTE } from '../../i18n/texte';

const F = TEXTE.detail.felder;
const NONE = TEXTE.server.unbekannt;

/**
 * The loaded server with the connection state (status, last seen, agent
 * version, inventory, capabilities, certificate, clock offset) taken from a
 * later refresh of the same server. The labels stay those of the loaded server, so a refresh never
 * touches the label editor.
 */
export function withFreshState(loaded: Server, fresh: Server | undefined): Server {
  if (!fresh || fresh.id !== loaded.id) {
    return loaded;
  }
  return {
    ...loaded,
    status: fresh.status,
    lastSeenAt: fresh.lastSeenAt,
    agentVersion: fresh.agentVersion,
    inventory: fresh.inventory,
    capabilities: fresh.capabilities,
    certificate: fresh.certificate,
    clockOffsetMs: fresh.clockOffsetMs,
    actionsClockOk: fresh.actionsClockOk,
  };
}

/** "vor 5 Minuten (07.12.2026, 15:50)" or "nie". */
export function lastSeenText(server: Server, now: Date, locale: string): string {
  const lastSeen = toDate(server.lastSeenAt);
  return lastSeen
    ? `${formatRelative(lastSeen, now, locale)} (${formatDateTime(lastSeen, locale)})`
    : TEXTE.server.nie;
}

/** Facts about the agent and the registration. */
export function agentItems(
  server: Server,
  now: Date,
  locale: string,
  lastPing: string,
): ZSpecItem[] {
  const created = toDate(server.createdAt);
  const items: ZSpecItem[] = [
    { term: F.id, value: server.id, mono: true },
    { term: F.agentVersion, value: server.agentVersion || NONE, mono: true },
    { term: F.registriert, value: created ? formatDateTime(created, locale) : NONE },
    { term: F.zuletzt, value: lastSeenText(server, now, locale) },
  ];
  if (lastPing) {
    items.push({ term: F.letzterPing, value: lastPing, mono: true });
  }
  return items;
}

/** Hardware and operating system as reported by the agent. */
export function inventoryItems(inventory: Inventory, locale: string): ZSpecItem[] {
  const boot = toDate(inventory.bootTime);
  const os = [inventory.osName, inventory.osVersion].filter(Boolean).join(' ');
  return [
    { term: F.hostname, value: inventory.hostname || NONE, mono: true },
    { term: F.os, value: os || NONE, note: inventory.osId || undefined },
    { term: F.kernel, value: inventory.kernel || NONE, mono: true },
    { term: F.arch, value: inventory.arch || NONE, mono: true },
    {
      term: F.cpu,
      value: inventory.cpuModel || NONE,
      note: inventory.cpuCount > 0 ? F.cpuKerne(inventory.cpuCount) : undefined,
    },
    {
      term: F.speicher,
      value: inventory.memoryTotalBytes > 0n ? formatBytes(inventory.memoryTotalBytes, locale) : NONE,
      mono: true,
    },
    { term: F.virtualisierung, value: inventory.virtualization || NONE },
    { term: F.bootzeit, value: boot ? formatDateTime(boot, locale) : NONE },
    { term: F.machineId, value: inventory.machineId || NONE, mono: true },
  ];
}

/** What the agent is allowed to do according to its local policy. */
export function capabilityItems(caps: Capabilities): ZSpecItem[] {
  const yesNo = (value: boolean) => (value ? TEXTE.detail.ja : TEXTE.detail.nein);
  return [
    { term: F.terminal, value: yesNo(caps.terminal) },
    { term: F.dateien, value: yesNo(caps.files) },
    {
      term: F.dateiwurzeln,
      value: caps.fileRoots.length > 0 ? caps.fileRoots.join(', ') : TEXTE.detail.keine,
      mono: caps.fileRoots.length > 0,
    },
    { term: F.firewall, value: yesNo(caps.firewall) },
    { term: F.firewallBackend, value: caps.firewallBackend || NONE, mono: true },
    { term: F.pakete, value: yesNo(caps.packages) },
    { term: F.paketmanager, value: caps.packageManager || NONE, mono: true },
    { term: F.benutzer, value: yesNo(caps.users) },
    { term: F.dienste, value: yesNo(caps.services) },
    { term: F.kubernetes, value: yesNo(caps.kubernetes) },
  ];
}

/** Inputs of one `z-metric` tile of the "current values" panel. */
export interface MetricItem {
  readonly label: string;
  readonly value: string;
  readonly unit: string;
  readonly percent: number | null;
  readonly sub: string;
}

/** The "current values" row of the detail page, built from the latest sample. */
export function liveItems(v: SampleView, locale: string): MetricItem[] {
  const M = TEXTE.detail.metrik;
  const decimal = (n: number) => new Intl.NumberFormat(locale, { maximumFractionDigits: 1 }).format(n);
  const usedOf = (used: bigint, total: bigint, percent: number | null, label: string): MetricItem =>
    percent === null
      ? { label, value: NONE, unit: '', percent: null, sub: '' }
      : {
          label,
          value: formatBytes(used, locale),
          unit: `/ ${formatBytes(total, locale)}`,
          percent,
          sub: M.prozent(formatPercent(percent, locale)),
        };
  const swap =
    v.swapTotalBytes > 0n
      ? usedOf(v.swapUsedBytes, v.swapTotalBytes, v.swapPercent, M.swap)
      : { label: M.swap, value: M.keinSwap, unit: '', percent: null, sub: '' };
  return [
    { label: M.cpu, value: decimal(v.cpuPercent), unit: '%', percent: v.cpuPercent, sub: '' },
    usedOf(v.memUsedBytes, v.memTotalBytes, v.memPercent, M.ram),
    swap,
    v.disk
      ? {
          label: M.disk,
          value: decimal(v.disk.percent),
          unit: '%',
          percent: v.disk.percent,
          sub: v.disk.mountpoint,
        }
      : { label: M.disk, value: NONE, unit: '', percent: null, sub: '' },
    { label: M.netzEin, value: formatRate(v.netRx, locale), unit: '', percent: null, sub: '' },
    { label: M.netzAus, value: formatRate(v.netTx, locale), unit: '', percent: null, sub: '' },
    {
      label: M.last,
      value: TEXTE.server.last(formatLoad(v.load1, locale), formatLoad(v.load5, locale), formatLoad(v.load15, locale)),
      unit: '',
      percent: null,
      sub: '',
    },
    { label: M.laufzeit, value: formatDuration(v.uptimeSeconds), unit: '', percent: null, sub: '' },
    {
      label: M.prozesse,
      value: new Intl.NumberFormat(locale).format(v.processCount),
      unit: '',
      percent: null,
      sub: v.time ? TEXTE.detail.stand(formatDateTime(v.time, locale)) : '',
    },
  ];
}
