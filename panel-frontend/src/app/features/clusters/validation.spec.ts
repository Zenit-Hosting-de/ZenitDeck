import {
  isClusterName,
  isPackageName,
  isSysctlKey,
  isSysctlValue,
  isTimeServer,
  normalizeSysctlKey,
  parseList,
  parseRoles,
} from './validation';

describe('isClusterName', () => {
  it.each([
    ['web', true],
    ['web-prod.eu_1', true],
    ['1st', true],
    ['', false],
    ['-web', false],
    ['web prod', false],
    ['web/prod', false],
    ['a'.repeat(64), false],
  ])('%j → %s', (name, want) => {
    expect(isClusterName(name, 63)).toBe(want);
  });
});

describe('parseRoles', () => {
  it.each([
    { text: '', want: { ok: true, roles: [] } },
    { text: 'web, db-primary  web', want: { ok: true, roles: ['db-primary', 'web'] } },
    { text: 'zone.a,cache_1', want: { ok: true, roles: ['cache_1', 'zone.a'] } },
    { text: 'Web', want: { ok: false, invalid: 'Web' } },
    { text: 'web;rm', want: { ok: false, invalid: 'web;rm' } },
    { text: 'a b c', max: 2, want: { ok: false, tooMany: true } },
  ])('$text', ({ text, max, want }) => {
    expect(parseRoles(text, max ?? 16)).toEqual(want);
  });
});

describe('sysctl rules', () => {
  it.each([
    ['net.ipv4.ip_forward', true],
    ['net/ipv4/ip_forward', true],
    ['vm.swappiness', true],
    ['kernel', false],
    ['net..ipv4', false],
    ['Net.ipv4', false],
    ['net.ipv4.$(id)', false],
  ])('isSysctlKey(%j) → %s', (key, want) => {
    expect(isSysctlKey(key)).toBe(want);
  });

  it('normalizes keys and checks values', () => {
    expect(normalizeSysctlKey(' net/ipv4/ip_forward ')).toBe('net.ipv4.ip_forward');
    expect(isSysctlValue('4096\t87380 6291456', 4096)).toBe(true);
    expect(isSysctlValue('1\n2', 4096)).toBe(false);
    expect(isSysctlValue('x'.repeat(10), 5)).toBe(false);
  });
});

describe('isTimeServer', () => {
  it.each([
    ['0.pool.ntp.org', true],
    ['ntp1', true],
    ['10.0.0.1', true],
    ['2001:db8::1', true],
    ['300.1.1.1', false],
    ['fe80::1%eth0', false],
    ['ntp server', false],
    ['-bad.example', false],
    ['', false],
  ])('%j → %s', (value, want) => {
    expect(isTimeServer(value)).toBe(want);
  });
});

describe('packages', () => {
  it.each([
    ['htop', true],
    ['libssl3:amd64', true],
    ['g++', true],
    ['python3.11', true],
    ['-rf', false],
    ['bad name', false],
    ['pkg;id', false],
  ])('isPackageName(%j) → %s', (name, want) => {
    expect(isPackageName(name)).toBe(want);
  });

  it('splits lists', () => {
    expect(parseList('htop\n chrony, curl\n\n')).toEqual(['htop', 'chrony', 'curl']);
  });
});
