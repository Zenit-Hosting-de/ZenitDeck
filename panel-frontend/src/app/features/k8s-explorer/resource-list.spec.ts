import { create } from '@bufbuild/protobuf';
import { K8sTableColumnSchema } from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { modeView, viewColumns } from './resource-list';
import { parseReplicas } from './scale-dialog';
import type { TableMode } from './resource-table';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

const col = (name: string, extra: { type?: string; format?: string; priority?: number } = {}) =>
  create(K8sTableColumnSchema, { name, type: 'string', ...extra });

describe('viewColumns', () => {
  const server = [
    col('Name', { format: 'name' }),
    col('Ready'),
    col('IP', { priority: 1 }),
    col('Age', { type: 'date' }),
  ];
  it.each([
    {
      name: 'namespaced across all namespaces adds the namespace column',
      namespaced: true,
      all: true,
      expected: ['name', 'namespace', 'text', 'age'],
    },
    { name: 'one namespace', namespaced: true, all: false, expected: ['name', 'text', 'age'] },
    { name: 'cluster scoped', namespaced: false, all: true, expected: ['name', 'text', 'age'] },
  ])('$name', ({ namespaced, all, expected }) => {
    const cols = viewColumns(server, namespaced, all);
    expect(cols.map((c) => c.kind)).toEqual(expected);
    expect(cols.at(-1)?.label).toBe(T.liste.alterSpalte);
  });

  it('falls back to a name column when the server sends none', () => {
    expect(viewColumns([], false, false)).toEqual([{ label: 'Name', index: -2, kind: 'name' }]);
  });
});

describe('modeView', () => {
  it.each<{ mode: TableMode; badge: string }>([
    { mode: 'loading', badge: 'neutral' },
    { mode: 'syncing', badge: 'info' },
    { mode: 'live', badge: 'success' },
    { mode: 'reconnecting', badge: 'warning' },
    { mode: 'polling', badge: 'info' },
    { mode: 'failed', badge: 'danger' },
  ])('$mode', ({ mode, badge }) => {
    expect(modeView(mode).badge).toBe(badge);
  });
});

describe('parseReplicas', () => {
  it.each([
    { text: '0', expected: 0 },
    { text: ' 3 ', expected: 3 },
    { text: '1000', expected: 1000 },
    { text: '1001', expected: undefined },
    { text: '-1', expected: undefined },
    { text: '2.5', expected: undefined },
    { text: '', expected: undefined },
  ])('"$text"', ({ text, expected }) => {
    expect(parseReplicas(text, 1000)).toBe(expected);
  });
});
