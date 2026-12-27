import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  BackupJobSchema,
  BackupRunKind,
  BackupRunSchema,
  BackupService,
  BackupSnapshotInfoSchema,
  BackupTargetSchema,
  VeleroBackupSchema,
  VeleroRestoreSchema,
  VeleroScheduleSchema,
  VeleroService,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { BackupsApi, type TargetInput } from './backups-api';

const TARGET_INPUT: TargetInput = {
  name: 'primary-s3',
  endpoint: 'https://s3.example.com',
  bucket: 'zenit-backups',
  prefix: 'prod',
  region: 'eu-central-1',
  pathStyle: true,
  accessKeyId: 'AKIA',
  secretAccessKey: 'SECRET',
};

describe('BackupsApi', () => {
  afterEach(() => TestBed.resetTestingModule());

  function setup() {
    const calls: { method: string; req: unknown; aborted?: boolean }[] = [];
    const target = create(BackupTargetSchema, { id: 'tgt-1', name: 'primary-s3' });
    const job = create(BackupJobSchema, { id: 'job-1', name: 'web-nightly' });
    const run = create(BackupRunSchema, { id: 'run-1', jobId: 'job-1' });
    const snap = create(BackupSnapshotInfoSchema, { id: 'snap-1' });
    const vBackup = create(VeleroBackupSchema, { name: 'vb-1' });
    const vSchedule = create(VeleroScheduleSchema, { name: 'vs-1' });
    const vRestore = create(VeleroRestoreSchema, { name: 'vr-1' });

    const transport = createRouterTransport((router) => {
      router.service(BackupService, {
        listTargets: (_req, ctx) => {
          calls.push({ method: 'listTargets', req: _req, aborted: ctx.signal.aborted });
          return { targets: [target] };
        },
        createTarget: (req) => {
          calls.push({ method: 'createTarget', req });
          return target;
        },
        updateTarget: (req) => {
          calls.push({ method: 'updateTarget', req });
          return target;
        },
        deleteTarget: (req) => {
          calls.push({ method: 'deleteTarget', req });
          return {};
        },
        listJobs: (req) => {
          calls.push({ method: 'listJobs', req });
          return { jobs: [job] };
        },
        createJob: (req) => {
          calls.push({ method: 'createJob', req });
          return job;
        },
        updateJob: (req) => {
          calls.push({ method: 'updateJob', req });
          return job;
        },
        deleteJob: (req) => {
          calls.push({ method: 'deleteJob', req });
          return {};
        },
        runJob: (req) => {
          calls.push({ method: 'runJob', req });
          return { runs: [run] };
        },
        listRuns: (req) => {
          calls.push({ method: 'listRuns', req });
          return { runs: [run] };
        },
        listSnapshots: (req) => {
          calls.push({ method: 'listSnapshots', req });
          return { snapshots: [snap], truncated: true };
        },
        restore: (req) => {
          calls.push({ method: 'restore', req });
          return req.snapshotId === 'missing-run' ? {} : { run };
        },
        runRestoreTest: (req) => {
          calls.push({ method: 'runRestoreTest', req });
          return { runs: [run] };
        },
      });
      router.service(VeleroService, {
        listBackups: (req) => {
          calls.push({ method: 'listVeleroBackups', req });
          return { installed: true, namespace: 'velero', backups: [vBackup] };
        },
        listSchedules: (req) => {
          calls.push({ method: 'listVeleroSchedules', req });
          return { installed: true, schedules: [vSchedule] };
        },
        createBackup: (req) => {
          calls.push({ method: 'createVeleroBackup', req });
          return req.name === 'missing-backup' ? {} : { backup: vBackup };
        },
        restore: (req) => {
          calls.push({ method: 'veleroRestore', req });
          return req.restoreName === 'missing-restore' ? {} : { restore: vRestore };
        },
      });
    });

    TestBed.configureTestingModule({ providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }] });
    return {
      api: TestBed.inject(BackupsApi),
      calls,
      target,
      job,
      run,
      snap,
      vBackup,
      vSchedule,
      vRestore,
    };
  }

  it('calls target CRUD RPCs and unwraps listTargets', async () => {
    const { api, calls, target } = setup();
    const ac = new AbortController();
    expect(await api.listTargets(ac.signal)).toEqual([target]);
    expect(await api.createTarget(TARGET_INPUT)).toEqual(target);
    expect(await api.updateTarget('tgt-1', 4, TARGET_INPUT)).toEqual(target);
    await api.deleteTarget('tgt-1', 'primary-s3');

    expect(calls[0]).toMatchObject({ method: 'listTargets', aborted: false });
    expect(calls[1].req).toMatchObject(TARGET_INPUT);
    expect(calls[2].req).toMatchObject({ id: 'tgt-1', version: 4, ...TARGET_INPUT });
    expect(calls[3].req).toMatchObject({ id: 'tgt-1', confirmName: 'primary-s3' });
  });

  it('calls job CRUD and runJob RPCs with default empty filters', async () => {
    const { api, calls, job, run } = setup();
    expect(await api.listJobs({})).toEqual([job]);
    expect(await api.listJobs({ serverId: 'srv-1', clusterId: 'cls-1' })).toEqual([job]);
    expect(await api.createJob({ name: 'web-nightly' })).toEqual(job);
    expect(await api.updateJob('job-1', 2, { name: 'web-nightly' })).toEqual(job);
    await api.deleteJob('job-1', 'web-nightly');
    expect(await api.runJob('job-1')).toEqual([run]);

    expect(calls[0].req).toMatchObject({ serverId: '', clusterId: '' });
    expect(calls[1].req).toMatchObject({ serverId: 'srv-1', clusterId: 'cls-1' });
    expect(calls[2].req).toMatchObject({ job: { name: 'web-nightly' } });
    expect(calls[3].req).toMatchObject({ id: 'job-1', version: 2, job: { name: 'web-nightly' } });
    expect(calls[4].req).toMatchObject({ id: 'job-1', confirmName: 'web-nightly' });
    expect(calls[5].req).toMatchObject({ id: 'job-1' });
  });

  it('calls runs, snapshots, restore, and runRestoreTest RPCs and unwraps responses', async () => {
    const { api, calls, run, snap } = setup();
    expect(await api.listRuns({})).toEqual([run]);
    expect(
      await api.listRuns({
        jobId: 'job-1',
        serverId: 'srv-1',
        kind: BackupRunKind.RESTORE_TEST,
        limit: 25,
        beforeId: 'run-9',
      }),
    ).toEqual([run]);
    const snapRes = await api.listSnapshots('job-1', 'srv-1', 50);
    expect(snapRes.snapshots).toEqual([snap]);
    expect(snapRes.truncated).toBe(true);

    expect(
      await api.restore('job-1', 'web-nightly', {
        serverId: 'srv-1',
        snapshotId: 'snap-1',
        targetPath: '/var/restore/web',
        databases: [],
      }),
    ).toEqual(run);
    expect(
      await api.restore('job-1', 'web-nightly', {
        serverId: 'srv-1',
        snapshotId: 'missing-run',
        targetPath: '/var/restore/web',
        databases: [],
      }),
    ).toBeUndefined();
    expect(await api.runRestoreTest('job-1', 'srv-1', 'snap-1')).toEqual([run]);

    expect(calls[0].req).toMatchObject({ jobId: '', serverId: '', limit: 0, beforeId: '' });
    expect(calls[1].req).toMatchObject({
      jobId: 'job-1',
      serverId: 'srv-1',
      kind: BackupRunKind.RESTORE_TEST,
      limit: 25,
      beforeId: 'run-9',
    });
    expect(calls[2].req).toMatchObject({ jobId: 'job-1', serverId: 'srv-1', limit: 50 });
    expect(calls[3].req).toMatchObject({
      jobId: 'job-1',
      confirmName: 'web-nightly',
      serverId: 'srv-1',
      snapshotId: 'snap-1',
      targetPath: '/var/restore/web',
    });
    expect(calls[5].req).toMatchObject({
      jobId: 'job-1',
      serverId: 'srv-1',
      snapshotId: 'snap-1',
    });
  });

  it('calls VeleroService RPCs and handles optional response messages', async () => {
    const { api, calls, vBackup, vSchedule, vRestore } = setup();
    const backups = await api.listVeleroBackups('k1');
    expect(backups).toMatchObject({ installed: true, namespace: 'velero', backups: [vBackup] });
    const schedules = await api.listVeleroSchedules('k1');
    expect(schedules).toMatchObject({ installed: true, schedules: [vSchedule] });

    expect(await api.createVeleroBackup('k1', { name: 'vb-1' })).toEqual(vBackup);
    expect(await api.createVeleroBackup('k1', { name: 'missing-backup' })).toBeUndefined();
    expect(await api.veleroRestore('k1', 'vb-1', { backupName: 'vb-1', restoreName: 'r1' })).toEqual(
      vRestore,
    );
    expect(
      await api.veleroRestore('k1', 'vb-1', { backupName: 'vb-1', restoreName: 'missing-restore' }),
    ).toBeUndefined();

    expect(calls[0].req).toMatchObject({ clusterId: 'k1' });
    expect(calls[1].req).toMatchObject({ clusterId: 'k1' });
    expect(calls[2].req).toMatchObject({ clusterId: 'k1', name: 'vb-1' });
    expect(calls[4].req).toMatchObject({
      clusterId: 'k1',
      confirmName: 'vb-1',
      backupName: 'vb-1',
      restoreName: 'r1',
    });
  });

  it('propagates ConnectError unchanged', async () => {
    const transport = createRouterTransport((router) => {
      router.service(BackupService, {
        listTargets: () => {
          throw new ConnectError('unavailable', Code.Unavailable);
        },
      });
    });
    TestBed.configureTestingModule({ providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }] });
    const api = TestBed.inject(BackupsApi);
    await expect(api.listTargets()).rejects.toMatchObject({
      code: Code.Unavailable,
      rawMessage: 'unavailable',
    });
  });
});
