import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  BackupJobSchema,
  BackupRunKind,
  BackupRunSchema,
  BackupRunStatus,
  BackupService,
  BackupSnapshotInfoSchema,
  type ListBackupRunsRequest,
  type ListBackupSnapshotsRequest,
  type RunBackupRestoreTestRequest,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import {
  ClusterMemberSchema,
  LogicalClusterSchema,
  LogicalClusterService,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { TEXTE } from '../../i18n/texte';
import { JobDetailPage } from './job-detail-page';
import { RestoreDialog } from './restore-dialog';

const T = TEXTE.backups;
const D = TEXTE.backups.detail;
const J = TEXTE.backups.jobs;
const V = TEXTE.backups.verlauf;
const F = TEXTE.backups.fehler;

const SERVER_JOB = create(BackupJobSchema, {
  id: 'job-1',
  name: 'web-nightly',
  targetId: 'tgt-1',
  targetName: 'primary-s3',
  serverId: 'srv-1',
  serverName: 'web-01',
  schedule: '0 3 * * *',
  timezone: 'Europe/Berlin',
  retention: { keepLast: 7, keepDaily: 0, keepWeekly: 0, keepMonthly: 0, keepYearly: 0 },
  sources: [
    { label: 'dir:/srv/app', source: { case: 'directory', value: { path: '/srv/app' } } },
  ],
  lastRestoreTest: create(BackupRunSchema, {
    id: 'rt-last',
    status: BackupRunStatus.SUCCEEDED,
  }),
});

const CLUSTER_JOB = create(BackupJobSchema, {
  id: 'job-2',
  name: 'shop-db',
  targetId: 'tgt-1',
  targetName: 'primary-s3',
  clusterId: 'cls-1',
  clusterName: 'shop',
  clusterRole: 'db',
  schedule: '',
  timezone: 'UTC',
  sources: [
    { label: 'dir:/var/lib/pg', source: { case: 'directory', value: { path: '/var/lib/pg' } } },
  ],
});

const SNAP_1 = create(BackupSnapshotInfoSchema, {
  id: '0193c6a0-aaaa-7000-8000-000000000001',
  time: timestampFromDate(new Date('2026-06-01T03:00:00Z')),
  sourceLabels: ['dir:/srv/app'],
  bytes: 2048n,
  storedBytes: 1024n,
});

interface SetupOptions {
  id?: string;
  server?: string;
  role?: Role;
  jobs?: ReturnType<typeof create<typeof BackupJobSchema>>[];
  jobsError?: ConnectError;
  jobsPromise?: Promise<{ jobs: ReturnType<typeof create<typeof BackupJobSchema>>[] }>;
  snapshots?: ReturnType<typeof create<typeof BackupSnapshotInfoSchema>>[];
  truncated?: boolean;
  snapshotsError?: ConnectError | (() => ConnectError | undefined);
  runs?: ReturnType<typeof create<typeof BackupRunSchema>>[];
  restoreResult?: ReturnType<typeof create<typeof BackupRunSchema>>;
  onRestoreTest?: (req: RunBackupRestoreTestRequest) => void;
}

async function setup(opts: SetupOptions = {}) {
  const snapshotReqs: ListBackupSnapshotsRequest[] = [];
  const runReqs: ListBackupRunsRequest[] = [];
  const testReqs: RunBackupRestoreTestRequest[] = [];
  const dialog = {
    open: vi.fn(() => ({ closed: of(opts.restoreResult) })),
  };
  const toast = { success: vi.fn(), error: vi.fn() };

  const transport = createRouterTransport((router) => {
    router.service(LogicalClusterService, {
      getCluster: (req) => ({
        cluster: create(LogicalClusterSchema, { id: req.clusterId, name: 'shop' }),
        members: [
          create(ClusterMemberSchema, {
            serverId: 'srv-db-1',
            serverName: 'db-01',
            roles: ['db'],
          }),
          create(ClusterMemberSchema, {
            serverId: 'srv-web-1',
            serverName: 'web-01',
            roles: ['web'],
          }),
        ],
      }),
    });
    router.service(BackupService, {
      listJobs: () => {
        if (opts.jobsPromise) {
          return opts.jobsPromise;
        }
        if (opts.jobsError) {
          throw opts.jobsError;
        }
        return { jobs: opts.jobs ?? [SERVER_JOB, CLUSTER_JOB] };
      },
      listSnapshots: (req) => {
        snapshotReqs.push(req);
        const err =
          typeof opts.snapshotsError === 'function' ? opts.snapshotsError() : opts.snapshotsError;
        if (err) {
          throw err;
        }
        return {
          snapshots: opts.snapshots ?? [SNAP_1],
          truncated: opts.truncated ?? false,
        };
      },
      listRuns: (req) => {
        runReqs.push(req);
        return {
          runs:
            opts.runs ?? [
              create(BackupRunSchema, {
                id: 'run-test-1',
                jobId: req.jobId,
                kind: BackupRunKind.RESTORE_TEST,
                status: BackupRunStatus.SUCCEEDED,
              }),
              create(BackupRunSchema, {
                id: 'run-bak-1',
                jobId: req.jobId,
                kind: BackupRunKind.BACKUP,
                status: BackupRunStatus.SUCCEEDED,
              }),
            ],
        };
      },
      runRestoreTest: (req) => {
        testReqs.push(req);
        opts.onRestoreTest?.(req);
        return { runs: [create(BackupRunSchema, { id: 'rt-new', jobId: req.jobId })] };
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.ADMIN }),
  );

  const fixture = TestBed.createComponent(JobDetailPage);
  fixture.componentRef.setInput('id', opts.id ?? 'job-1');
  if (opts.server !== undefined) {
    fixture.componentRef.setInput('server', opts.server);
  }
  if (opts.jobsPromise) {
    fixture.detectChanges();
  } else {
    await settle(fixture, 6);
  }
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, snapshotReqs, runReqs, testReqs, dialog, toast };
}

describe('JobDetailPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('shows a skeleton while jobs are loading and renders error alerts on failure', async () => {
    let resolveJobs!: (v: { jobs: ReturnType<typeof create<typeof BackupJobSchema>>[] }) => void;
    const pending = new Promise<{ jobs: ReturnType<typeof create<typeof BackupJobSchema>>[] }>(
      (r) => {
        resolveJobs = r;
      },
    );
    const loading = await setup({ jobsPromise: pending });
    expect(loading.el.querySelector('z-skeleton')).not.toBeNull();
    resolveJobs({ jobs: [SERVER_JOB] });
    await settle(loading.fixture, 6);
    expect(loading.el.textContent).toContain('web-nightly');
    loading.fixture.destroy();

    TestBed.resetTestingModule();
    const errored = await setup({
      jobsError: new ConnectError('backend down', Code.Unavailable),
    });
    expect(errored.el.textContent).toContain(D.ladeFehler);
    expect(errored.el.textContent).toContain(F.offline);
    expect(errored.el.textContent).toContain('backend down');
  });

  it('renders job details, truncated warning, and splits restore tests from other runs', async () => {
    const { el } = await setup({ truncated: true });
    expect(el.textContent).toContain('web-nightly');
    expect(el.textContent).toContain('web-01');
    expect(el.textContent).toContain('primary-s3');
    expect(el.textContent).toContain('dir:/srv/app');
    expect(el.textContent).toContain(D.snapshotsGekuerzt);
    expect(el.querySelectorAll('[data-testid="backup-snapshot-row"]')).toHaveLength(1);
    expect(el.textContent).toContain('0193c6a0');
    const panels = [...el.querySelectorAll('z-panel')];
    expect(panels[2].querySelectorAll('[data-testid="backup-run-row"]')).toHaveLength(1);
    expect(panels[3].querySelectorAll('[data-testid="backup-run-row"]')).toHaveLength(1);
  });

  it('shows empty states when snapshots and runs are empty', async () => {
    const { el } = await setup({ snapshots: [], runs: [] });
    expect(el.textContent).toContain(D.snapshotsLeer);
    expect(el.textContent).toContain(D.testsLeer);
    expect(el.textContent).toContain(V.leer);
  });

  it('shows snapshot error alert and retries loading snapshots', async () => {
    let fail = true;
    const { fixture, el, snapshotReqs } = await setup({
      snapshotsError: () =>
        fail ? new ConnectError('agent offline', Code.Unavailable) : undefined,
    });
    expect(el.textContent).toContain(D.snapshotsFehler);
    expect(el.textContent).toContain(F.offline);
    expect(snapshotReqs).toHaveLength(1);

    fail = false;
    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);

    expect(snapshotReqs).toHaveLength(2);
    expect(el.querySelectorAll('[data-testid="backup-snapshot-row"]')).toHaveLength(1);
  });

  it('filters cluster members by role and loads snapshots once a server is chosen', async () => {
    const { fixture, el, snapshotReqs } = await setup({ id: 'job-2' });
    expect(el.textContent).toContain(D.serverWaehlen);
    expect(snapshotReqs).toEqual([]);
    expect(buttonByText(el, D.testNeuester).disabled).toBe(true);

    const select = el.querySelector<HTMLSelectElement>('#bd-server')!;
    const optionValues = [...select.querySelectorAll('option')].map((o) => o.value);
    expect(optionValues).toEqual(['', 'srv-db-1']);

    select.value = 'srv-db-1';
    select.dispatchEvent(new Event('change'));
    await settle(fixture, 6);

    expect(snapshotReqs).toHaveLength(1);
    expect(snapshotReqs[0]).toMatchObject({ jobId: 'job-2', serverId: 'srv-db-1' });
    expect(buttonByText(el, D.testNeuester).disabled).toBe(false);
  });

  it('runs restore tests for newest or specific snapshot and handles errors', async () => {
    const { fixture, el, testReqs, runReqs, toast } = await setup();
    const initialRuns = runReqs.length;

    buttonByText(el, D.testNeuester).click();
    await settle(fixture, 6);
    expect(testReqs[0]).toMatchObject({ jobId: 'job-1', serverId: 'srv-1', snapshotId: '' });
    expect(toast.success).toHaveBeenCalledWith(J.testGestartet);
    expect(runReqs.length).toBeGreaterThan(initialRuns);

    el.querySelector<HTMLButtonElement>(`[aria-label="${D.testen('0193c6a0')}"]`)!.click();
    await settle(fixture, 6);
    expect(testReqs[1]).toMatchObject({
      jobId: 'job-1',
      serverId: 'srv-1',
      snapshotId: SNAP_1.id,
    });

    TestBed.resetTestingModule();
    const failing = await setup({
      onRestoreTest: () => {
        throw new ConnectError('busy', Code.FailedPrecondition);
      },
    });
    buttonByText(failing.el, D.testNeuester).click();
    await settle(failing.fixture, 6);
    expect(failing.toast.error).toHaveBeenCalledWith(`${F.abgelehnt} (busy)`);
    expect(failing.toast.success).not.toHaveBeenCalled();
  });

  it('opens RestoreDialog for admins, reloads on confirmation, and ignores cancel', async () => {
    const createdRun = create(BackupRunSchema, { id: 'restore-1', jobId: 'job-1' });
    const confirmed = await setup({ restoreResult: createdRun });
    const initialRuns = confirmed.runReqs.length;

    confirmed.el
      .querySelector<HTMLButtonElement>(`[aria-label="${D.wiederherstellen('0193c6a0')}"]`)!
      .click();
    await settle(confirmed.fixture, 6);

    expect(confirmed.dialog.open).toHaveBeenCalledWith(RestoreDialog, {
      data: { job: SERVER_JOB, serverId: 'srv-1', snapshot: SNAP_1 },
    });
    expect(confirmed.toast.success).toHaveBeenCalledWith(TEXTE.backups.restore.gestartet);
    expect(confirmed.runReqs.length).toBeGreaterThan(initialRuns);

    TestBed.resetTestingModule();
    const canceled = await setup({ restoreResult: undefined });
    const cancelInitialRuns = canceled.runReqs.length;
    canceled.el
      .querySelector<HTMLButtonElement>(`[aria-label="${D.wiederherstellen('0193c6a0')}"]`)!
      .click();
    await settle(canceled.fixture, 6);

    expect(canceled.dialog.open).toHaveBeenCalledTimes(1);
    expect(canceled.toast.success).not.toHaveBeenCalled();
    expect(canceled.runReqs.length).toBe(cancelInitialRuns);
  });

  it('gates test and restore actions by role (Admin vs Operator vs ReadOnly)', async () => {
    const admin = await setup({ role: Role.ADMIN });
    expect(admin.el.textContent).toContain(D.testNeuester);
    expect(admin.el.querySelector(`[aria-label="${D.testen('0193c6a0')}"]`)).not.toBeNull();
    expect(
      admin.el.querySelector(`[aria-label="${D.wiederherstellen('0193c6a0')}"]`),
    ).not.toBeNull();

    TestBed.resetTestingModule();
    const operator = await setup({ role: Role.OPERATOR });
    expect(operator.el.textContent).toContain(D.testNeuester);
    expect(operator.el.querySelector(`[aria-label="${D.testen('0193c6a0')}"]`)).not.toBeNull();
    expect(
      operator.el.querySelector(`[aria-label="${D.wiederherstellen('0193c6a0')}"]`),
    ).toBeNull();

    TestBed.resetTestingModule();
    const readonly = await setup({ role: Role.READONLY });
    expect(readonly.el.textContent).not.toContain(D.testNeuester);
    expect(readonly.el.querySelector(`[aria-label="${D.testen('0193c6a0')}"]`)).toBeNull();
    expect(
      readonly.el.querySelector(`[aria-label="${D.wiederherstellen('0193c6a0')}"]`),
    ).toBeNull();
  });

  it('reloads runs and snapshots when route id and server query param change', async () => {
    const { fixture, el, snapshotReqs, runReqs } = await setup({ id: 'job-1' });
    expect(el.textContent).toContain('web-nightly');
    expect(snapshotReqs.at(-1)).toMatchObject({ jobId: 'job-1', serverId: 'srv-1' });
    expect(runReqs.at(-1)).toMatchObject({ jobId: 'job-1' });

    fixture.componentRef.setInput('id', 'job-2');
    fixture.componentRef.setInput('server', 'srv-db-1');
    await settle(fixture, 6);

    expect(el.textContent).toContain('shop-db');
    expect(el.textContent).toContain(D.keinTest);
    expect(snapshotReqs.at(-1)).toMatchObject({ jobId: 'job-2', serverId: 'srv-db-1' });
    expect(runReqs.at(-1)).toMatchObject({ jobId: 'job-2' });

    // Unknown job renders no job detail panel.
    fixture.componentRef.setInput('id', 'missing-job');
    await settle(fixture, 6);
    expect(el.querySelector('z-panel')).toBeNull();
  });
});
