import { Injector, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { form } from '@angular/forms/signals';
import { DEFAULT_CLUSTERS_SETTINGS } from './clusters-settings';
import {
  configItemSchema,
  emptyItemModel,
  hasEditor,
  itemToModel,
  modelToSpecJson,
  ntpError,
  packagesError,
  rawSpecError,
  specSummary,
  sysctlListError,
  type ConfigItemModel,
} from './config-kinds';
import { testItem } from './testing';
import { TEXTE } from '../../i18n/texte';

const E = TEXTE.cluster.elementDialog;
const I = TEXTE.cluster.inhalt;
const LIMITS = DEFAULT_CLUSTERS_SETTINGS.limits;

describe('spec conversion', () => {
  it.each([
    {
      name: 'sysctl',
      item: testItem(),
      spec: { values: { 'net.ipv4.ip_forward': '1', 'vm.swappiness': '10' } },
    },
    {
      name: 'ntp',
      item: testItem({
        kind: 'ntp',
        specJson: '{"servers":["0.pool.ntp.org"],"require_synchronized":true,"max_offset_seconds":0.5}',
      }),
      spec: { servers: ['0.pool.ntp.org'], require_synchronized: true, max_offset_seconds: 0.5 },
    },
    {
      name: 'packages',
      item: testItem({ kind: 'packages', specJson: '{"installed":["htop"],"absent":["telnet"]}' }),
      spec: { installed: ['htop'], absent: ['telnet'] },
    },
    {
      name: 'unknown kind',
      item: testItem({ kind: 'ssh_keys', specJson: '{"keys":[{"user":"root"}]}' }),
      spec: { keys: [{ user: 'root' }] },
    },
  ])('round-trips $name', ({ item, spec }) => {
    expect(JSON.parse(modelToSpecJson(itemToModel(item)))).toEqual(spec);
  });

  it('normalizes sysctl keys and trims values', () => {
    const model: ConfigItemModel = {
      ...emptyItemModel('sysctl'),
      sysctl: [{ key: 'net/ipv4/ip_forward', value: ' 1 ' }],
    };
    expect(JSON.parse(modelToSpecJson(model))).toEqual({ values: { 'net.ipv4.ip_forward': '1' } });
  });

  it('knows the kinds with editor', () => {
    expect(hasEditor('sysctl')).toBe(true);
    expect(hasEditor('firewall')).toBe(false);
  });
});

describe('specSummary', () => {
  it.each([
    ['sysctl', '{"values":{"a.b":"1"}}', I.sysctl(1)],
    ['ntp', '{"servers":["a","b"],"require_synchronized":true}', I.ntp(2, true)],
    ['packages', '{"installed":["a"],"absent":["b","c"]}', I.packages(1, 2)],
    ['firewall', '{}', I.unbekannt],
    ['sysctl', 'not json', I.ungueltig],
  ])('%s %s', (kind, spec, want) => {
    expect(specSummary(kind, spec)).toBe(want);
  });
});

describe('list checks', () => {
  it('checks the sysctl table', () => {
    expect(sysctlListError([], LIMITS)).toBe(E.mindestensEinParameter);
    expect(
      sysctlListError(
        [
          { key: 'a.b', value: '1' },
          { key: 'a/b', value: '2' },
        ],
        LIMITS,
      ),
    ).toBe(E.schluesselDoppelt('a.b'));
    expect(sysctlListError([{ key: 'a.b', value: '1' }], { ...LIMITS, sysctlKeysMax: 0 })).toBe(
      E.zuVieleParameter(0),
    );
  });

  it('checks NTP', () => {
    const base = emptyItemModel('ntp');
    expect(ntpError({ ...base, ntpServers: [], ntpRequireSync: false }, LIMITS)).toBe(E.ntpLeer);
    expect(
      ntpError({ ...base, ntpServers: [{ host: 'A.pool' }, { host: 'a.pool' }] }, LIMITS),
    ).toBe(E.serverDoppelt('a.pool'));
    expect(ntpError({ ...base, ntpServers: [], ntpRequireSync: true }, LIMITS)).toBeUndefined();
  });

  it('checks packages', () => {
    const base = emptyItemModel('packages');
    expect(packagesError(base, LIMITS)).toBe(E.paketeLeer);
    expect(packagesError({ ...base, installed: 'htop', absent: 'htop' }, LIMITS)).toBe(
      E.paketDoppelt('htop'),
    );
    expect(packagesError({ ...base, installed: 'htop' }, LIMITS)).toBeUndefined();
  });

  it('checks raw JSON', () => {
    expect(rawSpecError('[]', LIMITS)).toBe(E.jsonUngueltig);
    expect(rawSpecError('{"a":1}', { ...LIMITS, specMaxBytes: 3 })).toBe(E.zuGross(3));
    expect(rawSpecError('{}', LIMITS)).toBeUndefined();
  });
});

describe('configItemSchema', () => {
  function validate(model: ConfigItemModel) {
    const injector = TestBed.inject(Injector);
    return form(signal(model), configItemSchema(LIMITS), { injector });
  }

  it('validates only the part of the chosen kind', () => {
    const f = validate({
      ...emptyItemModel('packages'),
      name: 'pakete',
      installed: 'htop',
      sysctl: [{ key: 'INVALID', value: '' }],
      rawJson: 'nope',
    });
    expect(f().valid()).toBe(true);
  });

  it('marks invalid sysctl rows and names', () => {
    const f = validate({
      ...emptyItemModel('sysctl'),
      name: '-bad',
      roles: 'Web',
      sysctl: [{ key: 'kernel', value: '1' }],
    });
    expect(f.name().errors()[0]?.message).toBe(TEXTE.cluster.dialog.nameFormat);
    expect(f.roles().errors()[0]?.message).toBe(TEXTE.cluster.rolleUngueltig('Web'));
    expect(f.sysctl[0].key().errors()[0]?.message).toBe(E.schluesselFormat);
  });

  it('marks invalid time servers and package names', () => {
    const ntp = validate({
      ...emptyItemModel('ntp'),
      name: 'zeit',
      ntpServers: [{ host: 'bad host' }],
      ntpMaxOffset: '9999',
    });
    expect(ntp.ntpServers[0].host().errors()[0]?.message).toBe(E.serverUngueltig);
    expect(ntp.ntpMaxOffset().errors()[0]?.message).toBe(E.abweichungUngueltig(3600));

    const pkgs = validate({ ...emptyItemModel('packages'), name: 'p', installed: 'ok\nbad name;' });
    expect(pkgs.installed().errors()[0]?.message).toBe(E.paketUngueltig('name;'));
  });
});
