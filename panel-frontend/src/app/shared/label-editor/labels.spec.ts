import {
  duplicateKey,
  formatLabel,
  labelsToRows,
  parseLabelFilter,
  rowsToLabels,
  sameLabels,
  type LabelFilterResult,
} from './labels';

describe('labels', () => {
  describe('parseLabelFilter', () => {
    it.each<{ text: string; want: LabelFilterResult }>([
      { text: '', want: { ok: true, labels: {} } },
      { text: '   ', want: { ok: true, labels: {} } },
      { text: 'env=prod', want: { ok: true, labels: { env: 'prod' } } },
      { text: ' env = prod , rolle=web ', want: { ok: true, labels: { env: 'prod', rolle: 'web' } } },
      { text: 'env=prod,,', want: { ok: true, labels: { env: 'prod' } } },
      { text: 'team=', want: { ok: true, labels: { team: '' } } },
      { text: 'zenit.de/zone=a=b', want: { ok: true, labels: { 'zenit.de/zone': 'a=b' } } },
      { text: 'env', want: { ok: false, invalidEntry: 'env' } },
      { text: '=prod', want: { ok: false, invalidEntry: '=prod' } },
      { text: 'Env=prod', want: { ok: false, invalidEntry: 'Env=prod' } },
      { text: 'env=prod, -x=1', want: { ok: false, invalidEntry: '-x=1' } },
    ])('parses "$text"', ({ text, want }) => {
      expect(parseLabelFilter(text)).toEqual(want);
    });
  });

  it('converts labels to sorted rows and back', () => {
    const rows = labelsToRows({ zone: 'a', env: 'prod' });
    expect(rows).toEqual([
      { key: 'env', value: 'prod' },
      { key: 'zone', value: 'a' },
    ]);
    expect(rowsToLabels(rows)).toEqual({ env: 'prod', zone: 'a' });
  });

  it.each([
    { name: 'trims keys and values', rows: [{ key: ' env ', value: ' prod ' }], want: { env: 'prod' } },
    { name: 'drops empty keys', rows: [{ key: ' ', value: 'x' }], want: {} },
  ])('rowsToLabels $name', ({ rows, want }) => {
    expect(rowsToLabels(rows)).toEqual(want);
  });

  it.each([
    { rows: [], want: undefined },
    { rows: [{ key: 'a', value: '1' }, { key: 'b', value: '2' }], want: undefined },
    { rows: [{ key: 'a', value: '1' }, { key: ' a', value: '2' }], want: 'a' },
    { rows: [{ key: '', value: '1' }, { key: '', value: '2' }], want: undefined },
  ])('duplicateKey of %j', ({ rows, want }) => {
    expect(duplicateKey(rows)).toBe(want);
  });

  it.each<{ a: Record<string, string>; b: Record<string, string>; want: boolean }>([
    { a: {}, b: {}, want: true },
    { a: { x: '1' }, b: { x: '1' }, want: true },
    { a: { x: '1' }, b: { x: '2' }, want: false },
    { a: { x: '1' }, b: { x: '1', y: '2' }, want: false },
  ])('sameLabels($a, $b) is $want', ({ a, b, want }) => {
    expect(sameLabels(a, b)).toBe(want);
  });

  it('formats labels as key=value', () => {
    expect(formatLabel('env', 'prod')).toBe('env=prod');
    expect(formatLabel('team', '')).toBe('team=');
  });
});
