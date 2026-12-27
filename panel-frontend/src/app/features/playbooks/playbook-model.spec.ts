import { PlaybookRunStatus, PlaybookStepStatus } from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import {
  definitionJson,
  emptyDefinition,
  initialParamValues,
  isSafePattern,
  listToText,
  mapToText,
  paramError,
  parseDefinition,
  rulesToText,
  runStatusView,
  runStepStatusView,
  textToList,
  textToMap,
  textToRules,
  toParamsJson,
  type ParamDef,
} from './playbook-model';
import { TEST_DEFINITION } from './testing';
import { TEXTE } from '../../i18n/texte';

const E = TEXTE.playbooks.wizard.fehler;

describe('paramError', () => {
  const int: ParamDef = { name: 'p', type: 'int', min: 1, max: 10, required: true };
  const str: ParamDef = { name: 's', type: 'string', pattern: '[a-z]+', max_length: 5 };
  const list: ParamDef = { name: 'l', type: 'list', max_items: 2, pattern: '[a-z]+' };
  const en: ParamDef = { name: 'e', type: 'enum', options: ['a', 'b'] };
  it.each([
    { p: int, v: '5', want: undefined },
    { p: int, v: '', want: E.pflicht },
    { p: int, v: '1.5', want: E.ganzzahl },
    { p: int, v: '0', want: E.min(1) },
    { p: int, v: '11', want: E.max(10) },
    { p: str, v: 'abc', want: undefined },
    { p: str, v: 'abc;rm', want: E.laenge(0, 5) },
    { p: str, v: 'AB', want: E.muster },
    { p: str, v: '', want: undefined },
    { p: list, v: 'a\nb', want: undefined },
    { p: list, v: 'a\nb\nc', want: E.eintraege(0, 2) },
    { p: list, v: 'a\na', want: E.doppelt },
    { p: list, v: 'a\nB', want: E.muster },
    { p: en, v: 'b', want: undefined },
    { p: en, v: 'c', want: E.option },
  ])('$p.name = "$v"', ({ p, v, want }) => {
    expect(paramError(p, v, 128)).toBe(want);
  });
});

describe('parameter values', () => {
  const params = parseDefinition(TEST_DEFINITION).parameters ?? [];
  it('takes the defaults', () => {
    expect(initialParamValues(params)).toEqual({
      port: '22',
      unit: 'nginx.service',
      fw: true,
      mode: 'a',
      ntp: 'pool.ntp.org',
    });
  });
  it('builds typed params JSON', () => {
    const json = toParamsJson(params, { port: '2222', unit: 'a.service', fw: false, mode: 'b', ntp: 'x\n\ny' });
    expect(JSON.parse(json)).toEqual({ port: 2222, unit: 'a.service', fw: false, mode: 'b', ntp: ['x', 'y'] });
  });
  it('leaves empty ints out so the default applies', () => {
    expect(JSON.parse(toParamsJson([{ name: 'n', type: 'int', default: 3 }], { n: '' }))).toEqual({});
  });
});

describe('definition conversion', () => {
  it('round-trips the definition and drops empty optional fields', () => {
    const d = parseDefinition(TEST_DEFINITION);
    d.steps[0].when = { facts: { os_family: [] }, param: '' };
    const out = JSON.parse(definitionJson(d));
    expect(out.steps[0].when).toBeUndefined();
    expect(out.parameters.length).toBe(5);
    expect(out.destructive).toBe(true);
  });
  it('rejects JSON without steps', () => {
    expect(() => parseDefinition('{"name":"x"}')).toThrow('steps');
    expect(() => parseDefinition('[1]')).toThrow();
    expect(() => parseDefinition('{')).toThrow(SyntaxError);
  });
  it('starts with one step', () => {
    expect(emptyDefinition().steps.length).toBe(1);
  });
});

describe('field text conversion', () => {
  it.each([
    { text: 'a\n b \n\n', want: ['a', 'b'] },
    { text: '${pkgs}', want: '${pkgs}' },
  ])('textToList($text)', ({ text, want }) => {
    expect(textToList(text)).toEqual(want);
  });
  it('lists back to text', () => {
    expect(listToText(['a', 'b'])).toBe('a\nb');
    expect(listToText('${x}')).toBe('${x}');
  });
  it('maps', () => {
    expect(textToMap('a.b=1\nbad\nc = 2')).toEqual({ 'a.b': '1', c: '2' });
    expect(mapToText({ x: '1' })).toBe('x=1');
  });
  it('firewall rules', () => {
    const rules = textToRules('accept tcp 22,8000-8080 10.0.0.0/8\naccept icmp\naccept tcp ${port} ${src}');
    expect(rules).toEqual([
      { action: 'accept', protocol: 'tcp', ports: [22, '8000-8080'], sources: ['10.0.0.0/8'] },
      { action: 'accept', protocol: 'icmp' },
      { action: 'accept', protocol: 'tcp', ports: ['${port}'], sources: '${src}' },
    ]);
    expect(rulesToText(rules)).toBe('accept tcp 22,8000-8080 10.0.0.0/8\naccept icmp\naccept tcp ${port} ${src}');
  });
});

describe('status views', () => {
  it('maps run and step states', () => {
    expect(runStatusView(PlaybookRunStatus.SUCCEEDED)).toEqual({ badge: 'success', text: TEXTE.playbooks.status.succeeded });
    expect(runStatusView(PlaybookRunStatus.FAILED).badge).toBe('danger');
    expect(runStepStatusView(PlaybookStepStatus.FAILED_IGNORED).badge).toBe('warning');
    expect(runStepStatusView(PlaybookStepStatus.UNSPECIFIED).text).toBe(TEXTE.playbooks.schrittStatus.unbekannt);
  });
});

describe('isSafePattern / ReDoS guard', () => {
  it.each([
    '(a+)+$',
    '(a*)*',
    '(a+)*',
    '(?:a+){2,}',
    '((a+)b)+',
    '(a+?)+',
    '(a|aa)+',
    '([a-zA-Z]+)*$',
    '(.*a){20}',
    '((?:a|aa))+',
    '(a)\\1+',
    '(?<a>x)\\k<a>',
    'a)|(?:b',
    '(unclosed',
    '[unclosed',
    'a'.repeat(257),
    '(?<unclosed',
  ])('rejects hostile or malformed pattern %s', (pattern) => {
    expect(isSafePattern(pattern)).toBe(false);
    const param: ParamDef = { name: 's', type: 'string', pattern };
    expect(paramError(param, 'a'.repeat(50) + '!', 128)).toBeUndefined();
  });

  it.each([
    '[a-z]+',
    '[0-9a-fA-F:.]+(/[0-9]{1,3})?',
    '[A-Za-z0-9.:-]+',
    '[a-z_][a-z0-9_-]{0,31}',
    '^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){31}$',
    '^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$',
    '\\\\1',
    '(?:foo|bar)',
    '([a-z]+)?',
  ])('allows safe pattern %s', (pattern) => {
    expect(isSafePattern(pattern)).toBe(true);
  });

  it('skips invalid regex syntax without throwing', () => {
    expect(paramError({ name: 's', type: 'string', pattern: '(?i)foo' }, 'FOO', 128)).toBeUndefined();
  });
});
