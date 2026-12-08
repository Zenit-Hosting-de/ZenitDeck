import { PluginMemberOperation } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { planView, prettyJson, stepKindText, toProtoOperation, toggledSet } from './plan-model';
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
});
