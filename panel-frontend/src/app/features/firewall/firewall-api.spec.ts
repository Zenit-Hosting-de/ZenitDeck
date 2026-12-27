import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import {
  FirewallService,
  type ApplyFirewallRequest,
  type CreateFirewallTemplateRequest,
  type DeleteFirewallTemplateRequest,
  type GetApplyStatusRequest,
  type GetFirewallRequest,
  type ListFirewallAppliesRequest,
  type PlanFirewallRequest,
  type RollbackFirewallRequest,
  type UpdateFirewallTemplateRequest,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { FirewallApi } from './firewall-api';
import { testApply, testPlan, testRuleset, testState, testTemplate } from './testing';

function setup(options: { emptyApply?: boolean; emptyTemplate?: boolean } = {}) {
  const calls = {
    getFirewall: [] as GetFirewallRequest[],
    plan: [] as PlanFirewallRequest[],
    apply: [] as ApplyFirewallRequest[],
    getApply: [] as GetApplyStatusRequest[],
    listApplies: [] as ListFirewallAppliesRequest[],
    rollback: [] as RollbackFirewallRequest[],
    listTemplates: 0,
    createTemplate: [] as CreateFirewallTemplateRequest[],
    updateTemplate: [] as UpdateFirewallTemplateRequest[],
    deleteTemplate: [] as DeleteFirewallTemplateRequest[],
  };
  const signals = {
    getFirewall: undefined as AbortSignal | undefined,
    plan: undefined as AbortSignal | undefined,
    getApply: undefined as AbortSignal | undefined,
    listApplies: undefined as AbortSignal | undefined,
    listTemplates: undefined as AbortSignal | undefined,
  };
  const transport = createRouterTransport((router) =>
    router.service(FirewallService, {
      getFirewall: (req, ctx) => {
        calls.getFirewall.push(req);
        signals.getFirewall = ctx.signal;
        return testState({ serverId: req.serverId });
      },
      planFirewall: (req, ctx) => {
        calls.plan.push(req);
        signals.plan = ctx.signal;
        return testPlan();
      },
      applyFirewall: (req) => {
        calls.apply.push(req);
        return { applyId: 'apply-42', jobId: 'job-42', warnings: [] };
      },
      getApplyStatus: (req, ctx) => {
        calls.getApply.push(req);
        signals.getApply = ctx.signal;
        return options.emptyApply ? {} : { apply: testApply({ id: req.applyId }) };
      },
      listApplies: (req, ctx) => {
        calls.listApplies.push(req);
        signals.listApplies = ctx.signal;
        return { applies: [testApply({ id: 'a-1' }), testApply({ id: 'a-2' })] };
      },
      rollbackFirewall: (req) => {
        calls.rollback.push(req);
        return { revertApplyId: 'apply-r', jobId: 'job-r' };
      },
      listTemplates: (_req, ctx) => {
        calls.listTemplates++;
        signals.listTemplates = ctx.signal;
        return { templates: [testTemplate()] };
      },
      createTemplate: (req) => {
        calls.createTemplate.push(req);
        return options.emptyTemplate ? {} : { template: testTemplate({ name: req.name }) };
      },
      updateTemplate: (req) => {
        calls.updateTemplate.push(req);
        return options.emptyTemplate
          ? {}
          : { template: testTemplate({ id: req.id, name: req.name }) };
      },
      deleteTemplate: (req) => {
        calls.deleteTemplate.push(req);
        return {};
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return { api: TestBed.inject(FirewallApi), calls, signals };
}

describe('FirewallApi', () => {
  it('loads firewall state with serverId and abort signal', async () => {
    const { api, calls, signals } = setup();
    const controller = new AbortController();
    const res = await api.getFirewall('srv-7', controller.signal);
    expect(res.serverId).toBe('srv-7');
    expect(calls.getFirewall[0]?.serverId).toBe('srv-7');
    expect(signals.getFirewall).toBeDefined();
  });

  it('plans a ruleset or a template name', async () => {
    const { api, calls, signals } = setup();
    const ruleset = testRuleset();
    const controller = new AbortController();

    await api.plan('srv-1', { ruleset }, controller.signal);
    expect(calls.plan[0]?.serverId).toBe('srv-1');
    expect(calls.plan[0]?.ruleset?.rules).toHaveLength(ruleset.rules.length);
    expect(calls.plan[0]?.templateName).toBe('');
    expect(signals.plan).toBeDefined();

    await api.plan('srv-2', { templateName: 'webserver' });
    expect(calls.plan[1]?.serverId).toBe('srv-2');
    expect(calls.plan[1]?.ruleset).toBeUndefined();
    expect(calls.plan[1]?.templateName).toBe('webserver');
  });

  it('applies a ruleset or a template with confirmation parameters', async () => {
    const { api, calls } = setup();
    const ruleset = testRuleset();

    const res1 = await api.apply({
      serverId: 'srv-1',
      source: { ruleset },
      rollbackAfterSeconds: 120,
      force: true,
      confirmName: 'web-01',
      expectedCurrentHash: 'hash-1',
    });
    expect(res1.applyId).toBe('apply-42');
    expect(calls.apply[0]).toEqual(
      expect.objectContaining({
        serverId: 'srv-1',
        templateName: '',
        rollbackAfterSeconds: 120,
        force: true,
        confirmName: 'web-01',
        expectedCurrentHash: 'hash-1',
      }),
    );
    expect(calls.apply[0]?.ruleset?.rules).toHaveLength(ruleset.rules.length);

    await api.apply({
      serverId: 'srv-2',
      source: { templateName: 'k3s node' },
      rollbackAfterSeconds: 0,
      force: false,
      confirmName: '',
      expectedCurrentHash: '',
    });
    expect(calls.apply[1]?.ruleset).toBeUndefined();
    expect(calls.apply[1]?.templateName).toBe('k3s node');
    expect(calls.apply[1]?.rollbackAfterSeconds).toBe(0);
    expect(calls.apply[1]?.force).toBe(false);
  });

  it('returns the apply from getApply and throws when the response omits it', async () => {
    const { api, calls, signals } = setup();
    const controller = new AbortController();
    const apply = await api.getApply('apply-11', controller.signal);
    expect(apply.id).toBe('apply-11');
    expect(calls.getApply[0]?.applyId).toBe('apply-11');
    expect(signals.getApply).toBeDefined();

    TestBed.resetTestingModule();
    const empty = setup({ emptyApply: true });
    await expect(empty.api.getApply('missing-1')).rejects.toThrow(
      'GetApplyStatus returned no apply for missing-1',
    );
  });

  it('lists applies with serverId, limit and abort signal', async () => {
    const { api, calls, signals } = setup();
    const controller = new AbortController();
    const list = await api.listApplies('srv-1', 15, controller.signal);
    expect(list.map((a) => a.id)).toEqual(['a-1', 'a-2']);
    expect(calls.listApplies[0]).toEqual(expect.objectContaining({ serverId: 'srv-1', limit: 15 }));
    expect(signals.listApplies).toBeDefined();
  });

  it('rolls back with default and explicit confirmation options', async () => {
    const { api, calls } = setup();
    const res = await api.rollback('srv-1', 'apply-1');
    expect(res.revertApplyId).toBe('apply-r');
    expect(calls.rollback[0]).toEqual(
      expect.objectContaining({
        serverId: 'srv-1',
        applyId: 'apply-1',
        force: false,
        confirmName: '',
      }),
    );

    await api.rollback('srv-1', 'apply-2', true, 'web-01');
    expect(calls.rollback[1]).toEqual(
      expect.objectContaining({
        serverId: 'srv-1',
        applyId: 'apply-2',
        force: true,
        confirmName: 'web-01',
      }),
    );
  });

  it('lists, creates, updates and deletes templates', async () => {
    const { api, calls, signals } = setup();
    const controller = new AbortController();
    const ruleset = testRuleset();

    const templates = await api.listTemplates(controller.signal);
    expect(templates.map((t) => t.id)).toEqual(['tpl-1']);
    expect(calls.listTemplates).toBe(1);
    expect(signals.listTemplates).toBeDefined();

    const created = await api.createTemplate({ name: 'mail', description: 'Mail', ruleset });
    expect(created?.name).toBe('mail');
    expect(calls.createTemplate[0]).toEqual(
      expect.objectContaining({ name: 'mail', description: 'Mail' }),
    );

    const updated = await api.updateTemplate('tpl-1', {
      name: 'web-v2',
      description: 'Updated',
      ruleset,
    });
    expect(updated?.id).toBe('tpl-1');
    expect(updated?.name).toBe('web-v2');
    expect(calls.updateTemplate[0]).toEqual(
      expect.objectContaining({ id: 'tpl-1', name: 'web-v2', description: 'Updated' }),
    );

    await api.deleteTemplate('tpl-1');
    expect(calls.deleteTemplate[0]?.id).toBe('tpl-1');
  });

  it('returns undefined when createTemplate or updateTemplate omits template', async () => {
    const { api } = setup({ emptyTemplate: true });
    const ruleset = testRuleset();
    expect(await api.createTemplate({ name: 'x', description: '', ruleset })).toBeUndefined();
    expect(
      await api.updateTemplate('tpl-x', { name: 'x', description: '', ruleset }),
    ).toBeUndefined();
  });
});
