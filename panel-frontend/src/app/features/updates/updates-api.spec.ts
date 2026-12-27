import { TestBed } from '@angular/core/testing';
import { timestampDate } from '@bufbuild/protobuf/wkt';
import { createRouterTransport } from '@connectrpc/connect';
import {
  InstallMode,
  JobState,
  RebootPolicy,
  UpdateService,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { UpdatesApi } from './updates-api';
import { testEvent, testJob, testServerUpdates } from './testing';

describe('UpdatesApi', () => {
  const calls: unknown[] = [];
  let omitJob = false;

  beforeEach(() => {
    calls.length = 0;
    omitJob = false;
    const transport = createRouterTransport((router) =>
      router.service(UpdateService, {
        listUpdates: (req) => {
          calls.push({ list: req.serverIds, labels: req.labels, summary: req.summaryOnly });
          return { servers: [testServerUpdates({ serverId: 'other' }), testServerUpdates()] };
        },
        refreshUpdates: (req) => {
          calls.push({ refresh: req.serverId });
          return { jobId: 'r1' };
        },
        installUpdates: (req) => {
          calls.push({
            install: req.serverId,
            mode: req.mode,
            names: req.names,
            autoremove: req.autoremove,
            policy: req.rebootPolicy,
            at: req.scheduleAt && timestampDate(req.scheduleAt).toISOString(),
          });
          return { jobId: 'i1' };
        },
        rebootServer: (req) => {
          calls.push({ reboot: req.serverId, name: req.confirmName, delay: req.delaySeconds });
          return { jobId: 'b1' };
        },
        updateAgents: (req) => {
          calls.push({
            updateAgents: req.serverIds,
            version: req.version,
            allowDowngrade: req.allowDowngrade,
          });
          return { version: req.version || '0.3.0', targets: [] };
        },
        listJobs: (req) => {
          calls.push({
            jobs: req.serverId,
            kind: req.kind,
            states: req.states,
            size: req.pageSize,
            token: req.pageToken,
          });
          return { jobs: [testJob()], nextPageToken: 'n' };
        },
        getJob: (req) => (omitJob ? {} : { job: testJob({ id: req.jobId }) }),
        cancelJob: (req) => ({ job: testJob({ id: req.jobId, state: JobState.CANCELED }) }),
        async *watchJob(req) {
          calls.push({ watch: req.jobId, after: req.afterSeq });
          yield testEvent(3);
          yield testEvent(4);
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
  });

  it('lists updates with filters', async () => {
    const api = TestBed.inject(UpdatesApi);
    const servers = await api.listUpdates({ labels: { env: 'prod' }, summaryOnly: true });
    expect(servers).toHaveLength(2);
    expect(calls).toEqual([{ list: [], labels: { env: 'prod' }, summary: true }]);
  });

  it('picks the requested server', async () => {
    const state = await TestBed.inject(UpdatesApi).getServerUpdates('srv-1');
    expect(state?.serverId).toBe('srv-1');
    expect(calls).toEqual([{ list: ['srv-1'], labels: {}, summary: false }]);
  });

  it('enqueues refresh, install and reboot', async () => {
    const api = TestBed.inject(UpdatesApi);
    expect(await api.refreshUpdates('srv-1')).toBe('r1');
    expect(
      await api.installUpdates({
        serverId: 'srv-1',
        mode: InstallMode.NAMES,
        names: ['openssl'],
        autoremove: true,
        rebootPolicy: RebootPolicy.IF_REQUIRED,
        scheduleAt: new Date('2026-12-08T02:00:00Z'),
      }),
    ).toBe('i1');
    expect(
      await api.installUpdates({
        serverId: 'srv-1',
        mode: InstallMode.ALL,
        names: [],
        autoremove: false,
        rebootPolicy: RebootPolicy.NEVER,
      }),
    ).toBe('i1');
    expect(await api.rebootServer('srv-1', 'web-01', 30)).toBe('b1');
    expect(calls).toEqual([
      { refresh: 'srv-1' },
      {
        install: 'srv-1',
        mode: InstallMode.NAMES,
        names: ['openssl'],
        autoremove: true,
        policy: RebootPolicy.IF_REQUIRED,
        at: '2026-12-08T02:00:00.000Z',
      },
      {
        install: 'srv-1',
        mode: InstallMode.ALL,
        names: [],
        autoremove: false,
        policy: RebootPolicy.NEVER,
        at: undefined,
      },
      { reboot: 'srv-1', name: 'web-01', delay: 30 },
    ]);
  });

  it('lists, loads and cancels jobs', async () => {
    const api = TestBed.inject(UpdatesApi);
    const page = await api.listJobs({ serverId: 'srv-1', states: [JobState.RUNNING], pageSize: 5 });
    expect(page.nextPageToken).toBe('n');
    expect(calls).toEqual([
      { jobs: 'srv-1', kind: '', states: [JobState.RUNNING], size: 5, token: '' },
    ]);
    expect((await api.getJob('j9')).id).toBe('j9');
    expect((await api.cancelJob('j9'))?.state).toBe(JobState.CANCELED);
  });

  it('streams job events', async () => {
    const onOpen = vi.fn();
    const seqs: bigint[] = [];
    for await (const e of TestBed.inject(UpdatesApi).watchJob('j1', 2n, { onOpen })) {
      seqs.push(e.seq);
    }
    expect(seqs).toEqual([3n, 4n]);
    expect(calls).toEqual([{ watch: 'j1', after: 2n }]);
  });

  it('uses default filters, handles missing server/job and sends updateAgents', async () => {
    const api = TestBed.inject(UpdatesApi);
    expect(await api.listUpdates()).toHaveLength(2);
    expect(await api.getServerUpdates('srv-missing')).toBeUndefined();
    expect((await api.listJobs()).jobs).toHaveLength(1);
    expect((await api.updateAgents(['srv-1', 'srv-2'], '0.2.0', true)).version).toBe('0.2.0');

    omitJob = true;
    await expect(api.getJob('j-missing')).rejects.toThrow('GetJob returned no job for j-missing');

    expect(calls).toEqual([
      { list: [], labels: {}, summary: false },
      { list: ['srv-missing'], labels: {}, summary: false },
      { jobs: '', kind: '', states: [], size: 0, token: '' },
      { updateAgents: ['srv-1', 'srv-2'], version: '0.2.0', allowDowngrade: true },
    ]);
  });
});
