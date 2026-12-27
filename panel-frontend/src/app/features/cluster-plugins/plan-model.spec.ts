import { Code, ConnectError } from '@connectrpc/connect';
import { PluginMemberOperation } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import {
  labelTexts,
  matchesServerFilter,
  planStaleReason,
  planView,
  prettyJson,
  stepKindText,
  toProtoOperation,
  toggledSet,
} from './plan-model';
import { pveJoinPlan, pveRemovePlan } from './testing';
import { TEXTE } from '../../i18n/texte';

const P = TEXTE.clusterPlugins.plan;

describe('plan model', () => {
  it('maps the operation', () => {
    expect(toProtoOperation('join')).toBe(PluginMemberOperation.JOIN);
    expect(toProtoOperation('remove')).toBe(PluginMemberOperation.REMOVE);
  });

  it.each([
    ['agent', P.schrittArten['agent']],
    ['membership_remove', P.schrittArten['membership_remove']],
    ['custom', 'custom'],
  ])('step kind %s', (kind, text) => {
    expect(stepKindText(kind)).toBe(text);
  });

  it('pretty prints JSON and keeps invalid JSON', () => {
    expect(prettyJson('{"a":1}')).toBe('{\n  "a": 1\n}');
    expect(prettyJson('{oops')).toBe('{oops');
  });

  it('groups the steps into numbered batches with server names', () => {
    const names = new Map([
      ['srv-1', 'node-01'],
      ['srv-4', 'node-04'],
    ]);
    const v = planView(pveJoinPlan(), names);
    expect(v.operationText).toBe(P.art['join']);
    expect(v.destructive).toBe(false);
    expect(v.needsSecret).toBe(true);
    expect(v.stepCount).toBe(4);
    expect(v.batches.map((b) => b.number)).toEqual([1, 2, 3, 4]);
    expect(v.batches[1].steps[0]).toMatchObject({
      name: 'join-node-04',
      server: 'node-04',
      role: 'node',
      needsSecret: true,
      kindText: P.schrittArten['agent'],
    });
    expect(v.batches[2].steps[0].server).toBe('node-01');
    expect(v.warnings).toHaveLength(1);
    expect(v.actionCount).toBe(2);
    expect(v.actionsJson).toContain('// join-node-04');
    expect(v.actionsJson).toContain('"peer": "10.0.0.1"');
  });

  it('orders batches by number and runs steps of one batch together', () => {
    const plan = pveJoinPlan({
      steps: [
        { name: 'b', batch: 5, kind: 'wait' },
        { name: 'a1', batch: 2, kind: 'agent', serverId: 'srv-x' },
        { name: 'a2', batch: 2, kind: 'agent', serverId: 'srv-y' },
      ],
    });
    const v = planView(plan, new Map());
    expect(v.batches.map((b) => b.steps.map((s) => s.name))).toEqual([['a1', 'a2'], ['b']]);
    expect(v.batches[0].steps[0].server).toBe('srv-x');
    expect(v.batches[1].steps[0].server).toBe(P.panel);
    expect(v.needsSecret).toBe(false);
    expect(v.actionCount).toBe(0);
    expect(v.actionsJson).toBe('');
  });

  it('marks destructive plans', () => {
    const v = planView(pveRemovePlan(), new Map());
    expect(v.destructive).toBe(true);
    expect(v.operationText).toBe(P.art['remove']);
  });

  it('toggles set entries immutably', () => {
    const a = new Set(['x']);
    const b = toggledSet(a, 'y', true);
    expect([...b]).toEqual(['x', 'y']);
    expect([...toggledSet(b, 'x', false)]).toEqual(['y']);
    expect([...a]).toEqual(['x']);
  });

  describe('planStaleReason', () => {
    const plain = { destructive: false, needsSecret: false };
    const err = (msg: string, code: Code) => new ConnectError(msg, code);

    it.each([
      [
        'destructive plan: confirm_name must be the cluster name',
        Code.FailedPrecondition,
        plain,
        'destructive',
      ],
      ['a destructive plan requires the role admin', Code.PermissionDenied, plain, 'destructive'],
      ['the plan needs pve_root_password', Code.InvalidArgument, plain, 'secret'],
      ['plan: removing node-03 would lose quorum', Code.FailedPrecondition, plain, 'changed'],
      [
        'plan: removing node-03 would lose quorum',
        Code.FailedPrecondition,
        { destructive: true, needsSecret: true },
        'changed',
      ],
    ] as const)('%s -> %s', (msg, code, shown, reason) => {
      expect(planStaleReason(err(msg, code), shown)).toBe(reason);
    });

    it.each([
      // The shown plan already asked for it: a new plan would not help.
      [
        'destructive plan: confirm_name must be the cluster name',
        Code.FailedPrecondition,
        { destructive: true, needsSecret: false },
      ],
      [
        'a destructive plan requires the role admin',
        Code.PermissionDenied,
        { destructive: true, needsSecret: false },
      ],
      [
        'the plan needs pve_root_password',
        Code.InvalidArgument,
        { destructive: false, needsSecret: true },
      ],
      ['a plan is already queued or running for this cluster', Code.FailedPrecondition, plain],
      ['fresh second factor required', Code.PermissionDenied, plain],
      ['plan: x', Code.Unavailable, plain],
    ] as const)('%s is not stale', (msg, code, shown) => {
      expect(planStaleReason(err(msg, code), shown)).toBeUndefined();
    });

    it('ignores other errors', () => {
      expect(planStaleReason(new Error('plan: x'), plain)).toBeUndefined();
    });
  });

  describe('server filter', () => {
    const web = { name: 'Web-01', labels: { env: 'prod', Role: 'Frontend' } };
    const db = { name: 'db-01', labels: { env: 'dev' } };
    const bare = { name: 'bare' };

    it.each([
      ['', [web, db, bare]],
      ['   ', [web, db, bare]],
      ['web', [web]],
      ['01', [web, db]],
      ['env=prod', [web]],
      ['ENV=pr', [web]],
      ['env=', [web, db]],
      ['role=frontend', [web]],
      ['prod', [web]],
      ['front', [web]],
      ['01 env=dev', [db]],
      ['env=prod db', []],
      ['=prod', []],
      ['bar', [bare]],
    ])('"%s"', (query, expected) => {
      expect([web, db, bare].filter((s) => matchesServerFilter(s, query))).toEqual(expected);
    });

    it('label texts are sorted key=value pairs', () => {
      expect(labelTexts({ z: '1', a: '', env: 'prod' })).toEqual(['a', 'env=prod', 'z=1']);
      expect(labelTexts(undefined)).toEqual([]);
    });

    it('matches empty labels, value-only terms, and treats leading = as literal text', () => {
      const bareNoLabels = { name: 'node=prod' };
      expect(matchesServerFilter(bareNoLabels, '=prod')).toBe(true);
      expect(matchesServerFilter(bareNoLabels, 'env=prod')).toBe(false);
      expect(matchesServerFilter({ name: 'node', labels: { role: '' } }, 'role=')).toBe(true);
    });
  });

  it('keeps unknown operation labels and skips blank actionJson steps', () => {
    const plan = pveJoinPlan({
      operation: 'rebalance',
      steps: [
        { name: 'blank', batch: 1, kind: 'wait', actionJson: '   ' },
        { name: 'empty', batch: 1, kind: 'finalize', actionJson: '' },
      ],
    });
    const v = planView(plan, new Map());
    expect(v.operationText).toBe('rebalance');
    expect(v.actionCount).toBe(0);
    expect(v.actionsJson).toBe('');
  });

  it('handles removing missing entries and adding existing entries in toggledSet', () => {
    const a = new Set(['x']);
    expect([...toggledSet(a, 'missing', false)]).toEqual(['x']);
    expect([...toggledSet(a, 'x', true)]).toEqual(['x']);
  });

  it('ignores TypeError and unrelated InvalidArgument / PermissionDenied / FailedPrecondition in planStaleReason', () => {
    const plain = { destructive: false, needsSecret: false };
    expect(planStaleReason(new TypeError('Failed to fetch'), plain)).toBeUndefined();
    expect(planStaleReason(new ConnectError('bad field', Code.InvalidArgument), plain)).toBeUndefined();
    expect(planStaleReason(new ConnectError('forbidden', Code.PermissionDenied), plain)).toBeUndefined();
    expect(planStaleReason(new ConnectError('conflict', Code.FailedPrecondition), plain)).toBeUndefined();
  });
});
