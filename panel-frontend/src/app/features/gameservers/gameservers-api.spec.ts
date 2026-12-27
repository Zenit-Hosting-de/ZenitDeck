import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  GameserverService,
  type GameserverInstance,
  type GameserverTemplate,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { GameserversApi } from './gameservers-api';
import { testInstance, testTemplate } from './testing';

interface RecordedCall {
  readonly method: string;
  readonly req: unknown;
  readonly signal?: AbortSignal;
}

function setup(
  overrides: Partial<{
    template: GameserverTemplate;
    instance: GameserverInstance | undefined;
    jobId: string;
    output: string;
    failMethod: string;
  }> = {},
) {
  const calls: RecordedCall[] = [];
  const template = overrides.template ?? testTemplate();
  const instance = 'instance' in overrides ? overrides.instance : testInstance();
  const jobId = overrides.jobId ?? 'job-1';
  const output = overrides.output ?? 'ok';

  const record = (method: string, req: unknown, ctx?: { signal?: AbortSignal }) => {
    calls.push({ method, req, signal: ctx?.signal });
    if (overrides.failMethod === method) {
      throw new ConnectError(`${method} failed`, Code.Unavailable);
    }
  };

  const transport = createRouterTransport((router) =>
    router.service(GameserverService, {
      listTemplates: (req, ctx) => {
        record('listTemplates', req, ctx);
        return { templates: [template] };
      },
      listInstances: (req, ctx) => {
        record('listInstances', req, ctx);
        return { instances: instance ? [instance] : [] };
      },
      getInstance: (req, ctx) => {
        record('getInstance', req, ctx);
        return { instance };
      },
      createInstance: (req, ctx) => {
        record('createInstance', req, ctx);
        return { instance, jobId };
      },
      updateInstance: (req, ctx) => {
        record('updateInstance', req, ctx);
        return { instance };
      },
      startInstance: (req, ctx) => {
        record('startInstance', req, ctx);
        return { instance };
      },
      stopInstance: (req, ctx) => {
        record('stopInstance', req, ctx);
        return { instance };
      },
      restartInstance: (req, ctx) => {
        record('restartInstance', req, ctx);
        return { instance };
      },
      updateGame: (req, ctx) => {
        record('updateGame', req, ctx);
        return { jobId };
      },
      checkGameUpdates: (req, ctx) => {
        record('checkGameUpdates', req, ctx);
        return { jobId };
      },
      deleteInstance: (req, ctx) => {
        record('deleteInstance', req, ctx);
        return { jobId };
      },
      sendConsoleCommand: (req, ctx) => {
        record('sendConsoleCommand', req, ctx);
        return { output };
      },
      createConsoleTicket: (req, ctx) => {
        record('createConsoleTicket', req, ctx);
        return { ticket: 'ticket-abc', path: '/ws/gameservers/console' };
      },
    }),
  );

  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });

  return { api: TestBed.inject(GameserversApi), calls, template, instance };
}

describe('GameserversApi', () => {
  it('lists templates and instances with abort signal', async () => {
    const { api, calls, template, instance } = setup();
    const ac = new AbortController();

    expect(await api.listTemplates(ac.signal)).toEqual([template]);
    expect(await api.listInstances(true, ac.signal)).toEqual([instance]);
    expect(await api.listInstances(false)).toEqual([instance]);

    expect(calls[0].method).toBe('listTemplates');
    expect(calls[0].signal).toBeDefined();
    expect(calls[1].method).toBe('listInstances');
    expect(calls[1].req).toMatchObject({ refresh: true });
    expect(calls[2].req).toMatchObject({ refresh: false });
  });

  it('requests players when getting an instance and handles undefined', async () => {
    const first = setup();
    const ac = new AbortController();
    expect(await first.api.getInstance('gs-1', ac.signal)).toEqual(first.instance);
    expect(first.calls[0].req).toMatchObject({ id: 'gs-1', players: true });

    TestBed.resetTestingModule();
    const missing = setup({ instance: undefined });
    expect(await missing.api.getInstance('gs-missing')).toBeUndefined();
  });

  it('creates and updates instances with cloned settings and resetKeys', async () => {
    const { api, calls, instance } = setup({ jobId: 'job-create' });
    const createSettings = { eula: 'true', motd: 'Hi' };
    const createRes = await api.create({
      serverId: 'srv-1',
      name: 'mc1',
      templateId: 'minecraft-java',
      gameVersion: '1.21.4',
      settings: createSettings,
      start: true,
    });
    expect(createRes.jobId).toBe('job-create');
    expect(createRes.instance).toEqual(instance);
    expect(calls[0].method).toBe('createInstance');
    expect(calls[0].req).toMatchObject({
      serverId: 'srv-1',
      name: 'mc1',
      templateId: 'minecraft-java',
      gameVersion: '1.21.4',
      settings: { eula: 'true', motd: 'Hi' },
      start: true,
    });

    const updateSettings = { motd: 'Updated' };
    const resetKeys = ['pvp'];
    const updated = await api.update({
      id: 'gs-1',
      expectedVersion: 4,
      settings: updateSettings,
      resetKeys,
      restart: false,
    });
    expect(updated).toEqual(instance);
    expect(calls[1].method).toBe('updateInstance');
    expect(calls[1].req).toMatchObject({
      id: 'gs-1',
      expectedVersion: 4,
      settings: { motd: 'Updated' },
      resetKeys: ['pvp'],
      restart: false,
    });
  });

  it('routes control verbs to start, stop, and restart RPCs', async () => {
    const { api, calls, instance } = setup();

    expect(await api.control('gs-1', 'start')).toEqual(instance);
    expect(await api.control('gs-1', 'stop')).toEqual(instance);
    expect(await api.control('gs-1', 'restart')).toEqual(instance);

    expect(calls.map((c) => c.method)).toEqual([
      'startInstance',
      'stopInstance',
      'restartInstance',
    ]);
    for (const c of calls) {
      expect(c.req).toMatchObject({ id: 'gs-1' });
    }
  });

  it('sends game update, update check, remove, command, and console ticket requests', async () => {
    const { api, calls } = setup({ jobId: 'job-99', output: 'Players: 0/20' });
    const ac = new AbortController();

    expect(await api.updateGame('gs-1', '1.21.5', true)).toBe('job-99');
    expect(await api.checkUpdates()).toBe('job-99');
    expect(await api.checkUpdates('srv-1')).toBe('job-99');
    expect(await api.remove('gs-1', 'mc1', true)).toBe('job-99');
    expect(await api.sendCommand('gs-1', 'list')).toBe('Players: 0/20');
    expect(await api.consoleTicket('gs-1', 200, ac.signal)).toMatchObject({
      ticket: 'ticket-abc',
      path: '/ws/gameservers/console',
    });

    expect(calls[0].req).toMatchObject({ id: 'gs-1', gameVersion: '1.21.5', validate: true });
    expect(calls[1].req).toMatchObject({ serverId: '' });
    expect(calls[2].req).toMatchObject({ serverId: 'srv-1' });
    expect(calls[3].req).toMatchObject({ id: 'gs-1', confirmName: 'mc1', removeData: true });
    expect(calls[4].req).toMatchObject({ id: 'gs-1', command: 'list' });
    expect(calls[5].req).toMatchObject({ id: 'gs-1', tailLines: 200 });
  });

  it('propagates ConnectError from the transport', async () => {
    const { api } = setup({ failMethod: 'listInstances' });
    await expect(api.listInstances(true)).rejects.toMatchObject({
      code: Code.Unavailable,
    });
  });
});
