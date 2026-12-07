import { describe, expect, it } from 'vitest';
import {
  GameserverInstanceState,
  GameserverRunStatus,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import {
  controls,
  createSettings,
  currentValues,
  initialValues,
  instanceBadge,
  playersText,
  portsText,
  settingLimits,
  settingsChange,
  validateName,
  validateSetting,
  validateSettings,
  validateVersion,
} from './gameservers-model';
import { DEFAULT_GAMESERVERS_SETTINGS } from './gameservers-settings';
import { testInstance, testTemplate } from './testing';
import { TEXTE } from '../../i18n/texte';

const E = TEXTE.gameserver.einstellungen;
const limits = settingLimits(DEFAULT_GAMESERVERS_SETTINGS);
const tpl = testTemplate();
const setting = (key: string) => tpl.settings.find((s) => s.key === key)!;

describe('validateSetting', () => {
  const cases: { key: string; value: string; error: string }[] = [
    { key: 'eula', value: '', error: E.pflicht },
    { key: 'eula', value: 'true', error: '' },
    { key: 'eula', value: 'false', error: E.auswahl },
    { key: 'motd', value: '', error: '' },
    { key: 'motd', value: 'Welcome!', error: '' },
    { key: 'motd', value: 'a\nenable-query=true', error: E.mehrzeilig },
    { key: 'motd', value: 'pay $5', error: E.zeichen },
    { key: 'motd', value: 'x'.repeat(60), error: E.laenge(0, 59) },
    { key: 'max_players', value: '500', error: '' },
    { key: 'max_players', value: '501', error: E.bereich('1', '500') },
    { key: 'max_players', value: '2.5', error: E.ganzzahl },
    { key: 'port', value: '25565', error: '' },
    { key: 'port', value: '80', error: E.port },
    { key: 'port', value: '70000', error: E.port },
    { key: 'rcon_password', value: '', error: '' },
    { key: 'rcon_password', value: 'short', error: E.laenge(12, 64) },
    { key: 'rcon_password', value: 'long-enough-secret', error: '' },
    { key: 'pvp', value: 'yes', error: E.auswahl },
    { key: 'level_name', value: 'my world', error: E.muster },
  ];
  for (const c of cases) {
    it(`${c.key}=${JSON.stringify(c.value)}`, () => {
      expect(validateSetting(setting(c.key), c.value, limits)).toBe(c.error);
    });
  }

  it('collects errors per key', () => {
    const errors = validateSettings(tpl.settings, { ...initialValues(tpl), port: '1' }, limits);
    expect(Object.keys(errors).sort()).toEqual(['eula', 'port']);
  });
});

describe('settings payloads', () => {
  it('sends changed and required values on create, no empty secrets', () => {
    const values = { ...initialValues(tpl), eula: 'true', motd: 'Hi' };
    expect(createSettings(tpl, values)).toEqual({ eula: 'true', motd: 'Hi' });
    expect(createSettings(tpl, { ...values, rcon_password: 'secret-secret' })).toMatchObject({
      rcon_password: 'secret-secret',
    });
  });

  it('builds the change of the settings form', () => {
    const inst = testInstance();
    const before = currentValues(tpl, inst);
    expect(before['rcon_password']).toBe('');
    const after = { ...before, motd: 'New', level_name: 'other', rcon_password: '' };
    expect(settingsChange(tpl, before, after, new Set(['max_players']))).toEqual({
      settings: { motd: 'New' },
      resetKeys: ['max_players'],
    });
    expect(
      settingsChange(tpl, before, { ...before, rcon_password: 'new-secret-123' }, new Set())
        .settings,
    ).toEqual({
      rcon_password: 'new-secret-123',
    });
  });
});

describe('instance views', () => {
  const cases: {
    name: string;
    state: GameserverInstanceState;
    status: GameserverRunStatus;
    connected: boolean;
    badge: string;
    ctl: { start: boolean; stop: boolean; restart: boolean };
  }[] = [
    {
      name: 'running',
      state: GameserverInstanceState.INSTALLED,
      status: GameserverRunStatus.RUNNING,
      connected: true,
      badge: 'Läuft',
      ctl: { start: false, stop: true, restart: true },
    },
    {
      name: 'stopped',
      state: GameserverInstanceState.INSTALLED,
      status: GameserverRunStatus.STOPPED,
      connected: true,
      badge: 'Gestoppt',
      ctl: { start: true, stop: false, restart: false },
    },
    {
      name: 'offline',
      state: GameserverInstanceState.INSTALLED,
      status: GameserverRunStatus.STOPPED,
      connected: false,
      badge: 'Gestoppt',
      ctl: { start: false, stop: false, restart: false },
    },
    {
      name: 'installing',
      state: GameserverInstanceState.INSTALLING,
      status: GameserverRunStatus.UNSPECIFIED,
      connected: true,
      badge: 'Wird installiert',
      ctl: { start: false, stop: false, restart: false },
    },
    {
      name: 'update failed',
      state: GameserverInstanceState.UPDATE_FAILED,
      status: GameserverRunStatus.STOPPED,
      connected: true,
      badge: 'Update fehlgeschlagen',
      ctl: { start: true, stop: false, restart: false },
    },
  ];
  for (const c of cases) {
    it(c.name, () => {
      const i = testInstance({ state: c.state, status: c.status, serverConnected: c.connected });
      expect(instanceBadge(i).text).toBe(c.badge);
      expect(controls(i)).toEqual(c.ctl);
    });
  }

  it('formats ports and players', () => {
    const i = testInstance({ ports: [{ name: 'g', protocol: 'udp', port: 2456 } as never] });
    expect(portsText(i.ports)).toBe('2456/udp');
    expect(playersText(i)).toBe('3 von 20');
    expect(playersText(testInstance({ playersKnown: false }))).toBe('–');
  });
});

describe('name and version', () => {
  const s = DEFAULT_GAMESERVERS_SETTINGS;
  const names: [string, boolean][] = [
    ['mc1', true],
    ['a', true],
    ['my-server', true],
    ['My', false],
    ['1mc', false],
    ['mc-', false],
    ['a--b', false],
    ['a'.repeat(27), false],
  ];
  for (const [name, ok] of names) {
    it(`name ${name}`, () => expect(validateName(name, s) === '').toBe(ok));
  }
  it('version', () => {
    expect(validateVersion('', s)).toBe('');
    expect(validateVersion('1.21.4', s)).toBe('');
    expect(validateVersion('1.21; rm', s)).not.toBe('');
  });
});
