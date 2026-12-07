import type { ZBadgeStatus } from 'zenit-ui';
import {
  GameserverInstanceState,
  GameserverRunStatus,
  GameserverSettingType,
  type GameserverInstance,
  type GameserverInstancePort,
  type GameserverSettingSchema,
  type GameserverTemplate,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import type { GameserversSettings } from './gameservers-settings';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.gameserver;

/** Badge text and colour. */
export interface BadgeView {
  readonly text: string;
  readonly badge: ZBadgeStatus;
}

/** Lifecycle state of an instance (installing, installed, ...). */
export function stateView(s: GameserverInstanceState): BadgeView {
  const Z = T.zustand;
  switch (s) {
    case GameserverInstanceState.INSTALLING:
      return { text: Z.installing, badge: 'info' };
    case GameserverInstanceState.INSTALLED:
      return { text: Z.installed, badge: 'success' };
    case GameserverInstanceState.UPDATING:
      return { text: Z.updating, badge: 'info' };
    case GameserverInstanceState.UNINSTALLING:
      return { text: Z.uninstalling, badge: 'warning' };
    case GameserverInstanceState.INSTALL_FAILED:
      return { text: Z.installFailed, badge: 'danger' };
    case GameserverInstanceState.UPDATE_FAILED:
      return { text: Z.updateFailed, badge: 'danger' };
    case GameserverInstanceState.UNINSTALL_FAILED:
      return { text: Z.uninstallFailed, badge: 'danger' };
    default:
      return { text: Z.unbekannt, badge: 'neutral' };
  }
}

/**
 * The badge of the list: a running job wins over the run status, a failed
 * job shows as such, otherwise the run status of the service.
 */
export function instanceBadge(i: GameserverInstance): BadgeView {
  return i.state === GameserverInstanceState.INSTALLED ? statusView(i.status) : stateView(i.state);
}

/** Run status of the systemd service. */
export function statusView(s: GameserverRunStatus): BadgeView {
  const S = T.status;
  switch (s) {
    case GameserverRunStatus.RUNNING:
      return { text: S.running, badge: 'success' };
    case GameserverRunStatus.STOPPED:
      return { text: S.stopped, badge: 'neutral' };
    case GameserverRunStatus.STARTING:
      return { text: S.starting, badge: 'warning' };
    case GameserverRunStatus.STOPPING:
      return { text: S.stopping, badge: 'warning' };
    case GameserverRunStatus.FAILED:
      return { text: S.failed, badge: 'danger' };
    case GameserverRunStatus.NOT_INSTALLED:
      return { text: S.notInstalled, badge: 'danger' };
    default:
      return { text: S.unbekannt, badge: 'neutral' };
  }
}

/** True while a job runs for the instance (install, update, uninstall). */
export function isBusy(i: GameserverInstance): boolean {
  return (
    i.state === GameserverInstanceState.INSTALLING ||
    i.state === GameserverInstanceState.UPDATING ||
    i.state === GameserverInstanceState.UNINSTALLING
  );
}

/** True if start/stop/restart, settings and the console are possible (panel Operable()). */
export function isOperable(i: GameserverInstance): boolean {
  return (
    i.state === GameserverInstanceState.INSTALLED ||
    i.state === GameserverInstanceState.UPDATE_FAILED
  );
}

/** Which control buttons make sense for the run status. */
export function controls(i: GameserverInstance): {
  start: boolean;
  stop: boolean;
  restart: boolean;
} {
  if (!isOperable(i) || !i.serverConnected) {
    return { start: false, stop: false, restart: false };
  }
  const running =
    i.status === GameserverRunStatus.RUNNING || i.status === GameserverRunStatus.STARTING;
  return { start: !running, stop: running, restart: running };
}

/** "25565/tcp, 25575/tcp". */
export function portsText(ports: readonly GameserverInstancePort[]): string {
  return ports.map((p) => `${p.port}/${p.protocol}`).join(', ');
}

/** "3 von 20" or "–" when unknown. */
export function playersText(i: GameserverInstance): string {
  return i.playersKnown ? T.spieler(i.playersOnline, i.playersMax) : T.keineAngabe;
}

// ---------------------------------------------------------------------------
// Settings form
// ---------------------------------------------------------------------------

/** Validation limits of the settings form. */
export interface SettingLimits {
  readonly forbidden: string;
  readonly minPort: number;
  readonly maxPort: number;
}

export function settingLimits(s: GameserversSettings): SettingLimits {
  return { forbidden: s.forbiddenValueChars, minPort: s.minPort, maxPort: s.maxPort };
}

/** Byte length of a string in UTF-8. */
function utf8Length(v: string): number {
  return new TextEncoder().encode(v).length;
}

function printable(v: string): boolean {
  for (const ch of v) {
    const c = ch.codePointAt(0) ?? 0;
    if (c < 0x20 || c === 0x7f || (c >= 0x80 && c < 0xa0)) {
      return false;
    }
  }
  return true;
}

/**
 * Checks one setting value like gamecatalog Setting.Check: an empty value
 * is fine unless required (the default applies); secrets left empty keep or
 * generate their value. Returns the German error or '' if valid.
 */
export function validateSetting(
  s: GameserverSettingSchema,
  value: string,
  limits: SettingLimits,
): string {
  const E = T.einstellungen;
  if (value === '') {
    return s.required && s.defaultValue === '' && s.type !== GameserverSettingType.SECRET
      ? E.pflicht
      : '';
  }
  if (!printable(value)) {
    return E.mehrzeilig;
  }
  switch (s.type) {
    case GameserverSettingType.INT: {
      if (!/^-?\d{1,18}$/.test(value)) {
        return E.ganzzahl;
      }
      const n = BigInt(value);
      if ((s.min !== 0n || s.max !== 0n) && (n < s.min || n > s.max)) {
        return E.bereich(String(s.min), String(s.max));
      }
      return '';
    }
    case GameserverSettingType.PORT: {
      if (!/^\d{1,5}$/.test(value)) {
        return E.port;
      }
      const n = Number(value);
      return n < limits.minPort || n > limits.maxPort ? E.port : '';
    }
    case GameserverSettingType.BOOL:
      return value === 'true' || value === 'false' ? '' : E.auswahl;
    case GameserverSettingType.ENUM:
      return s.options.includes(value) ? '' : E.auswahl;
    default:
      break;
  }
  const len = [...value].length;
  const max = s.maxLength || 256;
  if (len < s.minLength || len > max) {
    return E.laenge(s.minLength, max);
  }
  if ([...value].some((ch) => limits.forbidden.includes(ch))) {
    return E.zeichen;
  }
  if (s.pattern) {
    try {
      if (!new RegExp(s.pattern).test(value)) {
        return E.muster;
      }
    } catch {
      // A pattern the browser cannot compile (RE2 syntax) is checked by the panel.
    }
  }
  return utf8Length(value) > 4096 ? E.laenge(s.minLength, max) : '';
}

/** Validates every value; returns key → error for the invalid ones. */
export function validateSettings(
  schema: readonly GameserverSettingSchema[],
  values: Readonly<Record<string, string>>,
  limits: SettingLimits,
): Record<string, string> {
  const errors: Record<string, string> = {};
  for (const s of schema) {
    const err = validateSetting(s, values[s.key] ?? '', limits);
    if (err) {
      errors[s.key] = err;
    }
  }
  return errors;
}

/** The form values of a new instance: defaults, secrets empty. */
export function initialValues(t: GameserverTemplate): Record<string, string> {
  const out: Record<string, string> = {};
  for (const s of t.settings) {
    out[s.key] = s.type === GameserverSettingType.SECRET ? '' : s.defaultValue;
  }
  return out;
}

/** The form values of an existing instance: stored values, secrets empty. */
export function currentValues(
  t: GameserverTemplate,
  i: GameserverInstance,
): Record<string, string> {
  const out: Record<string, string> = {};
  for (const s of t.settings) {
    out[s.key] =
      s.type === GameserverSettingType.SECRET ? '' : (i.settings[s.key] ?? s.defaultValue);
  }
  return out;
}

/**
 * The settings to send on create: every value that differs from the
 * default, plus required ones; empty secrets are left out (the agent
 * generates them).
 */
export function createSettings(
  t: GameserverTemplate,
  values: Readonly<Record<string, string>>,
): Record<string, string> {
  const out: Record<string, string> = {};
  for (const s of t.settings) {
    const v = values[s.key] ?? '';
    if (v === '' && s.type === GameserverSettingType.SECRET) {
      continue;
    }
    if (v !== s.defaultValue || s.required) {
      out[s.key] = v;
    }
  }
  return out;
}

/**
 * The change of the settings form: changed values (immutable settings are
 * never sent; an empty secret keeps the stored one) and the keys reset to
 * their default.
 */
export function settingsChange(
  t: GameserverTemplate,
  before: Readonly<Record<string, string>>,
  after: Readonly<Record<string, string>>,
  reset: ReadonlySet<string>,
): { settings: Record<string, string>; resetKeys: string[] } {
  const settings: Record<string, string> = {};
  const resetKeys: string[] = [];
  for (const s of t.settings) {
    if (s.immutable) {
      continue;
    }
    if (reset.has(s.key)) {
      resetKeys.push(s.key);
      continue;
    }
    const v = after[s.key] ?? '';
    if (s.type === GameserverSettingType.SECRET) {
      if (v !== '') {
        settings[s.key] = v;
      }
      continue;
    }
    if (v !== (before[s.key] ?? '')) {
      settings[s.key] = v;
    }
  }
  return { settings, resetKeys };
}

/** Checks the instance name of the create wizard. */
export function validateName(name: string, settings: GameserversSettings): string {
  return new RegExp(settings.instanceNamePattern).test(name) && !name.includes('--')
    ? ''
    : T.anlegen.nameFalsch;
}

/** Checks a version field (empty = template default). */
export function validateVersion(version: string, settings: GameserversSettings): string {
  return version === '' || new RegExp(settings.versionPattern).test(version)
    ? ''
    : T.anlegen.versionFalsch;
}
