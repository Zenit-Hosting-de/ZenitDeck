import { create } from '@bufbuild/protobuf';
import { describe, expect, it } from 'vitest';
import { ComposeDeploymentSchema } from '../../../gen/zenitdeck/api/v1/containers_pb';
import {
  deployProgress,
  deploymentStateView,
  envChange,
  isTerminal,
  newEnvRow,
  storedEnvRows,
  validateEnv,
  type EnvRow,
} from './compose-model';
import { DEFAULT_COMPOSE_SETTINGS } from './compose-settings';
import { TEXTE } from '../../i18n/texte';

const limits = {
  keyPattern: new RegExp(DEFAULT_COMPOSE_SETTINGS.envKeyPattern),
  maxVars: 3,
  maxValueBytes: 8,
};

describe('validateEnv', () => {
  const E = TEXTE.compose.editor;
  const cases: {
    name: string;
    rows: EnvRow[];
    valid: boolean;
    error?: string;
    listError?: string;
  }[] = [
    { name: 'empty', rows: [], valid: true },
    { name: 'blank new row ignored', rows: [newEnvRow()], valid: true },
    { name: 'valid', rows: [newEnvRow('DB_HOST', 'db'), newEnvRow('_X', '')], valid: true },
    { name: 'bad key', rows: [newEnvRow('1ABC', 'x')], valid: false, error: E.keyUngueltig },
    { name: 'key with dash', rows: [newEnvRow('A-B', 'x')], valid: false, error: E.keyUngueltig },
    {
      name: 'duplicate',
      rows: [newEnvRow('A', '1'), newEnvRow('A', '2')],
      valid: false,
      error: E.keyDoppelt,
    },
    {
      name: 'value too long',
      rows: [newEnvRow('A', 'ääääää')],
      valid: false,
      error: E.wertZuLang(8),
    },
    {
      name: 'too many',
      rows: [newEnvRow('A'), newEnvRow('B'), newEnvRow('C'), newEnvRow('D')],
      valid: false,
      listError: E.zuVieleVariablen(3),
    },
    {
      name: 'removed rows do not count',
      rows: [
        ...storedEnvRows(['A', 'B', 'C']).map((r) => ({ ...r, removed: true })),
        newEnvRow('A', 'x'),
      ],
      valid: true,
    },
  ];
  for (const c of cases) {
    it(c.name, () => {
      const v = validateEnv(c.rows, limits);
      expect(v.valid).toBe(c.valid);
      if (c.error) {
        expect([...v.rowErrors.values()]).toContain(c.error);
      }
      expect(v.listError).toBe(c.listError ?? '');
    });
  }
});

describe('envChange', () => {
  it('sets new and changed values, keeps untouched stored ones, removes marked ones', () => {
    const stored = storedEnvRows(['KEEP', 'CHANGE', 'DROP']);
    const rows: EnvRow[] = [
      ...stored.map((r) =>
        r.key === 'CHANGE'
          ? { ...r, value: 'new' }
          : r.key === 'DROP'
            ? { ...r, removed: true }
            : r,
      ),
      newEnvRow('ADDED', 'v'),
      newEnvRow('EMPTY', ''),
      newEnvRow('', 'ignored'),
      { ...newEnvRow('GONE', 'x'), removed: true },
    ];
    expect(envChange(rows)).toEqual({
      env: { CHANGE: 'new', ADDED: 'v', EMPTY: '' },
      removeKeys: ['DROP'],
    });
  });
  it('stored rows are sorted and masked', () => {
    const rows = storedEnvRows(['B', 'A']);
    expect(rows.map((r) => [r.key, r.stored, r.secret, r.value])).toEqual([
      ['A', true, true, ''],
      ['B', true, true, ''],
    ]);
  });
});

describe('deployments', () => {
  const dep = (serverId: string, state: string, jobId: string) =>
    create(ComposeDeploymentSchema, { id: serverId, serverId, state, jobId, stackId: 's1' });

  const states: [string, string, boolean][] = [
    ['deployed', 'success', true],
    ['failed', 'danger', true],
    ['deploying', 'info', false],
    ['pending', 'warning', false],
    ['stopped', 'neutral', true],
  ];
  for (const [state, badge, terminal] of states) {
    it(state, () => {
      expect(deploymentStateView(state).badge).toBe(badge);
      expect(isTerminal(state)).toBe(terminal);
    });
  }

  it('tracks progress of the started jobs only', () => {
    const jobs = new Set(['j1', 'j2']);
    const list = [
      dep('a', 'deployed', 'j1'),
      dep('b', 'deployed', 'old'),
      dep('c', 'deployed', 'x'),
    ];
    expect(deployProgress(list, ['a', 'b'], jobs)).toMatchObject({
      done: 1,
      ok: 1,
      total: 2,
      finished: false,
    });
    const later = [dep('a', 'deployed', 'j1'), dep('b', 'failed', 'j2')];
    expect(deployProgress(later, ['a', 'b'], jobs)).toMatchObject({
      done: 2,
      ok: 1,
      total: 2,
      finished: true,
    });
  });
});
