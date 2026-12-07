import {
  checkCidr,
  cidrContains,
  cidrOverlap,
  isCron5,
  isEndpoint,
  isHostOrIp,
  isNodeName,
  isServerUrl,
  parseCidr,
  parseIp,
} from './net-validation';

describe('k8s provisioning net validation', () => {
  it.each([
    { text: '10.0.0.1', v6: false },
    { text: '255.255.255.255', v6: false },
    { text: '::1', v6: true },
    { text: 'fd00::', v6: true },
    { text: '2001:db8:0:0:0:0:0:1', v6: true },
    { text: '256.1.1.1', v6: undefined },
    { text: '1.2.3', v6: undefined },
    { text: 'fd00::1::2', v6: undefined },
    { text: '1:2:3:4:5:6:7:8:9', v6: undefined },
    { text: 'host', v6: undefined },
  ])('parseIp($text)', ({ text, v6 }) => {
    expect(parseIp(text)?.v6).toBe(v6);
  });

  it.each([
    { text: '10.42.0.0/16', min: 8, max: 22, problem: undefined },
    { text: '10.42.1.0/16', min: 8, max: 22, problem: 'hostBits' },
    { text: '10.0.0.0/24', min: 8, max: 22, problem: 'prefixLength' },
    { text: '10.0.0.0/33', min: 8, max: 22, problem: 'invalid' },
    { text: '10.0.0.0', min: 8, max: 22, problem: 'invalid' },
    { text: 'fd00::/56', min: 8, max: 22, problem: undefined },
    { text: 'fd00::/120', min: 8, max: 22, problem: 'prefixLength' },
    { text: 'x/16', min: 8, max: 22, problem: 'invalid' },
  ])('checkCidr($text) = $problem', ({ text, min, max, problem }) => {
    expect(checkCidr(text, min, max)).toBe(problem);
  });

  it.each([
    { a: '10.42.0.0/16', b: '10.43.0.0/16', overlap: false },
    { a: '10.0.0.0/8', b: '10.43.0.0/16', overlap: true },
    { a: '10.43.0.0/16', b: '10.0.0.0/8', overlap: true },
    { a: 'fd00::/56', b: '10.0.0.0/8', overlap: false },
  ])('cidrOverlap($a, $b) = $overlap', ({ a, b, overlap }) => {
    expect(cidrOverlap(parseCidr(a)!, parseCidr(b)!)).toBe(overlap);
  });

  it('cidrContains checks the network part', () => {
    const net = parseCidr('10.43.0.0/16')!;
    expect(cidrContains(net, parseIp('10.43.0.10')!)).toBe(true);
    expect(cidrContains(net, parseIp('10.44.0.10')!)).toBe(false);
    expect(cidrContains(net, parseIp('::1')!)).toBe(false);
  });

  it.each([
    { text: 'k8s.example.com', ok: true },
    { text: '192.0.2.10', ok: true },
    { text: 'bad_name', ok: false },
    { text: '', ok: false },
  ])('isHostOrIp($text) = $ok', ({ text, ok }) => {
    expect(isHostOrIp(text)).toBe(ok);
  });

  it.each([
    { text: 's3.example.com', ok: true },
    { text: 'minio:9000', ok: true },
    { text: '[fd00::1]:9000', ok: true },
    { text: 'https://s3.example.com', ok: false },
    { text: 's3.example.com/bucket', ok: false },
    { text: 'minio:99999', ok: false },
  ])('isEndpoint($text) = $ok', ({ text, ok }) => {
    expect(isEndpoint(text)).toBe(ok);
  });

  it.each([
    { text: 'https://k8s.example.com:6443', ok: true },
    { text: 'https://[fd00::1]:9345', ok: true },
    { text: 'http://k8s.example.com:6443', ok: false },
    { text: 'https://k8s.example.com', ok: false },
  ])('isServerUrl($text) = $ok', ({ text, ok }) => {
    expect(isServerUrl(text)).toBe(ok);
  });

  it.each([
    { text: '0 */6 * * *', ok: true },
    { text: '15 2 * * 1-5', ok: true },
    { text: '0,30 * * * *', ok: true },
    { text: '0 */6 * *', ok: false },
    { text: '@daily', ok: false },
    { text: '0 * * * * *', ok: false },
  ])('isCron5($text) = $ok', ({ text, ok }) => {
    expect(isCron5(text)).toBe(ok);
  });

  it.each([
    { name: 'web-01', ok: true },
    { name: 'Web-01', ok: true },
    { name: 'web_01', ok: false },
    { name: '-web', ok: false },
    { name: 'a'.repeat(64), ok: false },
  ])('isNodeName($name) = $ok', ({ name, ok }) => {
    expect(isNodeName(name)).toBe(ok);
  });
});
