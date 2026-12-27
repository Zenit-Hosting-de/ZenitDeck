import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport, type HandlerContext } from '@connectrpc/connect';
import { RolloutStrategySchema } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import {
  PlaybookRunStatus,
  PlaybookService,
} from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { PlaybooksApi, clusterTarget, serversTarget } from './playbooks-api';
import { testPlan, testPlaybook } from './testing';

interface CapturedCall {
  readonly method: string;
  readonly req: unknown;
  readonly signal: AbortSignal;
  readonly abortedAtCall: boolean;
}

describe('PlaybooksApi', () => {
  let calls: CapturedCall[];
  let emptyResponses: boolean;

  function setup() {
    calls = [];
    emptyResponses = false;
    const record = (method: string, req: unknown, ctx: HandlerContext) => {
      calls.push({ method, req, signal: ctx.signal, abortedAtCall: ctx.signal.aborted });
    };
    const transport = createRouterTransport((router) => {
      router.service(PlaybookService, {
        listPlaybooks: (req, ctx) => {
          record('listPlaybooks', req, ctx);
          return { playbooks: [testPlaybook()], schemaJson: '{"type":"object"}' };
        },
        getPlaybook: (req, ctx) => {
          record('getPlaybook', req, ctx);
          return emptyResponses ? {} : { playbook: testPlaybook({ id: req.id }) };
        },
        createPlaybook: (req, ctx) => {
          record('createPlaybook', req, ctx);
          return emptyResponses ? {} : { playbook: testPlaybook({ id: 'pb-new' }) };
        },
        updatePlaybook: (req, ctx) => {
          record('updatePlaybook', req, ctx);
          return emptyResponses ? {} : { playbook: testPlaybook({ id: req.id }) };
        },
        deletePlaybook: (req, ctx) => {
          record('deletePlaybook', req, ctx);
          return {};
        },
        planPlaybook: (req, ctx) => {
          record('planPlaybook', req, ctx);
          return emptyResponses ? {} : { plan: testPlan() };
        },
        runPlaybook: (req, ctx) => {
          record('runPlaybook', req, ctx);
          return { runId: 'run-42', rolloutId: 'ro-42' };
        },
        listRuns: (req, ctx) => {
          record('listRuns', req, ctx);
          return {
            runs: [
              { id: 'run-1', playbookName: 'demo', status: PlaybookRunStatus.SUCCEEDED, serverCount: 2, createdBy: 'alice' },
            ],
          };
        },
        getRun: (req, ctx) => {
          record('getRun', req, ctx);
          return emptyResponses
            ? {}
            : {
                run: {
                  id: req.id,
                  playbookName: 'demo',
                  status: PlaybookRunStatus.RUNNING,
                },
              };
        },
      });
    });

    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
    return TestBed.inject(PlaybooksApi);
  }

  it('lists playbooks with schema and forwards abort signal', async () => {
    const api = setup();
    const ac = new AbortController();
    const res = await api.listPlaybooks(ac.signal);
    expect(res.playbooks.map((p) => p.id)).toEqual(['pb-1']);
    expect(res.schemaJson).toBe('{"type":"object"}');
    expect(calls).toHaveLength(1);
    expect(calls[0].method).toBe('listPlaybooks');
    expect(calls[0].signal).toBeInstanceOf(AbortSignal);
    expect(calls[0].abortedAtCall).toBe(false);
  });

  it('aborts listPlaybooks, getPlaybook, listRuns, and getRun when AbortSignal is aborted', async () => {
    const api = setup();
    const listAc = new AbortController();
    listAc.abort();
    await expect(api.listPlaybooks(listAc.signal)).rejects.toThrow();

    const getAc = new AbortController();
    getAc.abort();
    await expect(api.getPlaybook('pb-1', getAc.signal)).rejects.toThrow();

    const runsAc = new AbortController();
    runsAc.abort();
    await expect(api.listRuns('pb-1', 10, runsAc.signal)).rejects.toThrow();

    const runAc = new AbortController();
    runAc.abort();
    await expect(api.getRun('run-1', runAc.signal)).rejects.toThrow();
  });

  it('gets, creates, updates, and deletes playbooks', async () => {
    const api = setup();
    const ac = new AbortController();
    const fetched = await api.getPlaybook('pb-9', ac.signal);
    expect(fetched.id).toBe('pb-9');

    const created = await api.createPlaybook('{"name":"a","steps":[]}');
    expect(created.id).toBe('pb-new');

    const updated = await api.updatePlaybook('pb-9', '{"name":"b","steps":[]}');
    expect(updated.id).toBe('pb-9');

    await api.deletePlaybook('pb-9');

    expect(calls.map((c) => c.method)).toEqual([
      'getPlaybook',
      'createPlaybook',
      'updatePlaybook',
      'deletePlaybook',
    ]);
    expect(calls[0].req).toMatchObject({ id: 'pb-9' });
    expect(calls[0].signal).toBeInstanceOf(AbortSignal);
    expect(calls[1].req).toMatchObject({ definitionJson: '{"name":"a","steps":[]}' });
    expect(calls[2].req).toMatchObject({ id: 'pb-9', definitionJson: '{"name":"b","steps":[]}' });
    expect(calls[3].req).toMatchObject({ id: 'pb-9' });
  });

  it('plans a playbook for server and cluster targets and starts a run', async () => {
    const api = setup();
    const srvTarget = serversTarget(['srv-1', 'srv-2']);
    const clTarget = clusterTarget('cl-1', ['web', 'db']);
    const strategy = create(RolloutStrategySchema, {
      batchSize: 2,
      maxFailures: 1,
      pauseBetweenSeconds: 30,
    });

    const srvPlan = await api.planPlaybook('pb-1', '{"port":22}', srvTarget, true);
    expect(srvPlan.id).toBe('plan-1');

    const clPlan = await api.planPlaybook('pb-2', '{}', clTarget, false);
    expect(clPlan.id).toBe('plan-1');

    const started = await api.runPlaybook('plan-1', strategy, 'demo');
    expect(started).toEqual({ runId: 'run-42', rolloutId: 'ro-42' });

    expect(calls[0].req).toMatchObject({
      playbookId: 'pb-1',
      paramsJson: '{"port":22}',
      includeMaintenance: true,
      target: { target: { case: 'servers', value: { serverIds: ['srv-1', 'srv-2'] } } },
    });
    expect(calls[1].req).toMatchObject({
      playbookId: 'pb-2',
      paramsJson: '{}',
      includeMaintenance: false,
      target: { target: { case: 'cluster', value: { clusterId: 'cl-1', roles: ['web', 'db'] } } },
    });
    expect(calls[2].req).toMatchObject({
      planId: 'plan-1',
      confirmName: 'demo',
      strategy: { batchSize: 2, maxFailures: 1, pauseBetweenSeconds: 30 },
    });
  });

  it('lists and gets runs while forwarding abort signals', async () => {
    const api = setup();
    const ac1 = new AbortController();
    const runs = await api.listRuns('pb-1', 25, ac1.signal);
    expect(runs).toHaveLength(1);
    expect(runs[0].id).toBe('run-1');

    const ac2 = new AbortController();
    const run = await api.getRun('run-7', ac2.signal);
    expect(run.id).toBe('run-7');
    expect(run.status).toBe(PlaybookRunStatus.RUNNING);

    expect(calls[0].req).toMatchObject({ playbookId: 'pb-1', limit: 25 });
    expect(calls[0].signal).toBeInstanceOf(AbortSignal);
    expect(calls[1].req).toMatchObject({ id: 'run-7' });
    expect(calls[1].signal).toBeInstanceOf(AbortSignal);
  });

  it('throws on empty required response payloads', async () => {
    const api = setup();
    emptyResponses = true;
    await expect(api.getPlaybook('pb-1')).rejects.toThrow('empty response');
    await expect(api.createPlaybook('{}')).rejects.toThrow('empty response');
    await expect(api.updatePlaybook('pb-1', '{}')).rejects.toThrow('empty response');
    await expect(api.planPlaybook('pb-1', '{}', serversTarget(['srv-1']), false)).rejects.toThrow('empty response');
    await expect(api.getRun('run-1')).rejects.toThrow('empty response');
  });

  it('builds defensive copies in target helpers', () => {
    const ids = ['srv-1'];
    const srv = serversTarget(ids);
    ids.push('srv-2');
    expect(srv.target).toEqual({ case: 'servers', value: expect.objectContaining({ serverIds: ['srv-1'] }) });

    const roles = ['web'];
    const cl = clusterTarget('cl-1', roles);
    roles.push('db');
    expect(cl.target).toEqual({
      case: 'cluster',
      value: expect.objectContaining({ clusterId: 'cl-1', roles: ['web'] }),
    });
  });
});
