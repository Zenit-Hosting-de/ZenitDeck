import { toDraftRule } from './firewall-model';
import {
  addressError,
  commentError,
  destinationsError,
  emptyRuleModel,
  interfaceError,
  modelToRule,
  portsError,
  ruleToModel,
} from './rule-form';
import { testRule } from './testing';

describe('rule form', () => {
  it.each([
    { text: '', protocol: 'tcp', error: undefined },
    { text: '22, 80-90', protocol: 'udp', error: undefined },
    { text: '22-21', protocol: 'tcp', error: '„22-21“ ist kein gültiger Port' },
    { text: '1 2 3', protocol: 'tcp', error: 'Höchstens 2 Ports' },
    { text: '22', protocol: 'icmp', error: 'Ports gibt es nur für TCP und UDP.' },
    { text: '', protocol: 'any', error: undefined },
  ] as const)('portsError("$text", $protocol)', ({ text, protocol, error }) => {
    const got = portsError(text, protocol, 2);
    if (error === undefined) {
      expect(got).toBeUndefined();
    } else {
      expect(got).toContain(error);
    }
  });

  it.each([
    { text: '', error: undefined },
    { text: '10.0.0.0/8, 2001:db8::/48', error: undefined },
    { text: '10.0.0.300', error: '„10.0.0.300“ ist keine gültige Adresse' },
    { text: '0.0.0.0/0', error: 'passt auf jede Adresse' },
    { text: '1.1.1.1 2.2.2.2 3.3.3.3', error: 'Höchstens 2 Adressen' },
  ])('addressError("$text")', ({ text, error }) => {
    const got = addressError(text, 2);
    if (error === undefined) {
      expect(got).toBeUndefined();
    } else {
      expect(got).toContain(error);
    }
  });

  it.each([
    { src: '10.0.0.0/8', dst: '192.0.2.1', error: false },
    { src: '10.0.0.0/8', dst: '2001:db8::1', error: true },
    { src: '10.0.0.0/8, 2001:db8::/32', dst: '2001:db8::1', error: false },
    { src: '', dst: '2001:db8::1', error: false },
  ])('destinationsError checks address families ($src -> $dst)', ({ src, dst, error }) => {
    expect(destinationsError(src, dst, 8) !== undefined).toBe(error);
  });

  it.each([
    { text: '', ok: true },
    { text: 'eth0', ok: true },
    { text: 'br-1a2b.100', ok: true },
    { text: 'eth 0', ok: false },
    { text: 'averyveryverylongname', ok: false },
  ])('interfaceError("$text")', ({ text, ok }) => {
    expect(interfaceError(text) === undefined).toBe(ok);
  });

  it.each([
    { text: 'SSH (admin) 10.0.0.0/8, port 22:tcp +', ok: true },
    { text: 'Umlaut ä', ok: false },
    { text: 'semi;colon', ok: false },
    { text: 'x'.repeat(65), ok: false },
  ])('commentError("$text")', ({ text, ok }) => {
    expect(commentError(text, 64) === undefined).toBe(ok);
  });

  it('round-trips a rule through the form model', () => {
    const rule = toDraftRule(
      testRule({
        ports: [
          { from: 22, to: 0 },
          { from: 6000, to: 6010 },
        ],
        destinations: ['10.0.0.1'],
        interface: 'eth0',
        log: true,
      }),
    );
    const model = ruleToModel(rule);
    expect(model).toEqual(
      expect.objectContaining({
        ports: '22, 6000-6010',
        sources: '192.0.2.0/24',
        destinations: '10.0.0.1',
        iface: 'eth0',
        log: true,
      }),
    );
    const back = modelToRule(model, rule);
    expect(back).toEqual(rule);
  });

  it('creates a new rule without id and drops ports of other protocols', () => {
    const rule = modelToRule({
      ...emptyRuleModel(),
      protocol: 'icmp',
      ports: '22',
      comment: ' ping ',
    });
    expect(rule.id).toBe('');
    expect(rule.key).not.toBe('');
    expect(rule.ports).toEqual([]);
    expect(rule.comment).toBe('ping');
  });

  it('handles invalid destinations, invalid sources, and empty comment edge cases', () => {
    expect(destinationsError('10.0.0.0/8', 'bad-dst', 8)).toContain('keine gültige Adresse');
    expect(destinationsError('bad-src', '2001:db8::1', 8)).toBeUndefined();
    expect(portsError('80', 'any', 4)).toContain('Ports gibt es nur für TCP und UDP.');
    expect(commentError('', 64)).toBeUndefined();
    expect(commentError('   ', 64)).toBeUndefined();
  });
});
