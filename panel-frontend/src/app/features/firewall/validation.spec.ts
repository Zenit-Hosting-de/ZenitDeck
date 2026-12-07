import {
  FAMILY_V4,
  FAMILY_V6,
  checkAddresses,
  checkPorts,
  formatPorts,
  hasControlCharacters,
  isIPv4,
  isIPv6,
  isTemplateName,
  parseAddress,
  splitList,
} from './validation';

describe('firewall validation', () => {
  it.each([
    { text: '10.0.0.1', ok: true },
    { text: '255.255.255.255', ok: true },
    { text: '0.0.0.0', ok: true },
    { text: '256.1.1.1', ok: false },
    { text: '01.2.3.4', ok: false },
    { text: '1.2.3', ok: false },
    { text: '1.2.3.4.5', ok: false },
    { text: 'a.b.c.d', ok: false },
  ])('isIPv4($text) = $ok', ({ text, ok }) => {
    expect(isIPv4(text)).toBe(ok);
  });

  it.each([
    { text: '::', ok: true },
    { text: '::1', ok: true },
    { text: '2001:db8::', ok: true },
    { text: '2001:db8:0:0:0:0:0:1', ok: true },
    { text: 'fe80::1:2:3:4', ok: true },
    { text: '::ffff:192.0.2.1', ok: true },
    { text: '2001:db8::1::2', ok: false },
    { text: '2001:db8:0:0:0:0:0:0:1', ok: false },
    { text: '2001:db8:0:0:0:0:1', ok: false },
    { text: ':1::', ok: false },
    { text: '12345::', ok: false },
    { text: 'g::1', ok: false },
    { text: '::ffff:999.0.2.1', ok: false },
    { text: '1.2.3.4', ok: false },
  ])('isIPv6($text) = $ok', ({ text, ok }) => {
    expect(isIPv6(text)).toBe(ok);
  });

  it.each([
    { text: '10.0.0.0/8', want: { family: FAMILY_V4, bits: 8 } },
    { text: '192.0.2.7', want: { family: FAMILY_V4, bits: 32 } },
    { text: '2001:db8::/32', want: { family: FAMILY_V6, bits: 32 } },
    { text: '::1', want: { family: FAMILY_V6, bits: 128 } },
    { text: '10.0.0.0/33', want: undefined },
    { text: '2001:db8::/129', want: undefined },
    { text: '10.0.0.0/8/1', want: undefined },
    { text: '10.0.0.0/x', want: undefined },
    { text: 'example.com', want: undefined },
  ])('parseAddress($text)', ({ text, want }) => {
    expect(parseAddress(text)).toEqual(want);
  });

  it.each([
    { text: '', max: 4, want: { ok: true, family: 0, addresses: [] } },
    {
      text: '10.0.0.0/8, 2001:db8::/32',
      max: 4,
      want: { ok: true, family: FAMILY_V4 | FAMILY_V6, addresses: ['10.0.0.0/8', '2001:db8::/32'] },
    },
    { text: '10.0.0.0/8 nope', max: 4, want: { ok: false, invalid: 'nope' } },
    { text: '0.0.0.0/0', max: 4, want: { ok: false, matchesAll: '0.0.0.0/0' } },
    { text: '::/0', max: 4, want: { ok: false, matchesAll: '::/0' } },
    { text: '1.1.1.1 2.2.2.2 3.3.3.3', max: 2, want: { ok: false, tooMany: true } },
  ])('checkAddresses("$text")', ({ text, max, want }) => {
    expect(checkAddresses(text, max)).toEqual(want);
  });

  it.each([
    { text: '', want: { ok: true, ranges: [] } },
    { text: '22', want: { ok: true, ranges: [{ from: 22, to: 22 }] } },
    {
      text: '80, 443 8000-8100',
      want: {
        ok: true,
        ranges: [
          { from: 80, to: 80 },
          { from: 443, to: 443 },
          { from: 8000, to: 8100 },
        ],
      },
    },
    { text: '6000:6010', want: { ok: true, ranges: [{ from: 6000, to: 6010 }] } },
    { text: '0', want: { ok: false, invalid: '0' } },
    { text: '65536', want: { ok: false, invalid: '65536' } },
    { text: '100-90', want: { ok: false, invalid: '100-90' } },
    { text: 'ssh', want: { ok: false, invalid: 'ssh' } },
    { text: '1,2,3,4', want: { ok: false, tooMany: true } },
  ])('checkPorts("$text")', ({ text, want }) => {
    expect(checkPorts(text, 3)).toEqual(want);
  });

  it('formats port ranges', () => {
    expect(
      formatPorts([
        { from: 22, to: 22 },
        { from: 8000, to: 8100 },
      ]),
    ).toBe('22, 8000-8100');
  });

  it('splits lists at commas, semicolons and whitespace', () => {
    expect(splitList(' a, b;c\n d ,, ')).toEqual(['a', 'b', 'c', 'd']);
  });

  it.each([
    { name: 'webserver', ok: true },
    { name: 'k3s node', ok: true },
    { name: 'a.b_c-d', ok: true },
    { name: ' leading', ok: false },
    { name: '-x', ok: false },
    { name: 'bad/name', ok: false },
    { name: 'x'.repeat(64), ok: false },
    { name: '', ok: false },
  ])('isTemplateName("$name") = $ok', ({ name, ok }) => {
    expect(isTemplateName(name, 63)).toBe(ok);
  });

  it('detects control characters but allows line breaks and tabs', () => {
    expect(hasControlCharacters('line\nnext\tcol')).toBe(false);
    expect(hasControlCharacters('bell\u0007')).toBe(true);
  });
});
