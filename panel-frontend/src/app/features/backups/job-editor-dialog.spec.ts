import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import {
  BackupDatabaseType,
  BackupJobSchema,
  BackupService,
  BackupTargetSchema,
  type BackupJob,
  type CreateBackupJobRequest,
  type UpdateBackupJobRequest,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import {
  LogicalClusterSchema,
  LogicalClusterService,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { TEXTE } from '../../i18n/texte';
import { JobEditorDialog, type JobEditorData } from './job-editor-dialog';

const T = TEXTE.backups;
const E = TEXTE.backups.editor;
const F = TEXTE.backups.fehler;

const FRESH_MFA = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);

const TARGET_1 = create(BackupTargetSchema, {
  id: 'tgt-1',
  name: 'primary-s3',
  bucket: 'zenit-backups',
});
const TARGET_2 = create(BackupTargetSchema, {
  id: 'tgt-2',
  name: 'archive-s3',
  bucket: 'zenit-archive',
});

const SERVER_JOB = create(BackupJobSchema, {
  id: 'job-1',
  version: 3,
  name: 'web-nightly',
  description: 'Web app files and db',
  enabled: true,
  targetId: 'tgt-1',
  targetName: 'primary-s3',
  serverId: 'srv-1',
  serverName: 'web-01',
  engine: 'restic',
  schedule: '0 3 * * *',
  timezone: 'Europe/Berlin',
  retention: { keepLast: 5, keepDaily: 7, keepWeekly: 4, keepMonthly: 2, keepYearly: 1 },
  restoreTestEnabled: true,
  restoreTestSchedule: '0 5 * * 0',
  sources: [
    {
      label: 'dir:/srv/app',
      source: {
        case: 'directory',
        value: { path: '/srv/app', include: ['*.php'], exclude: ['cache/*'] },
      },
    },
    {
      label: 'pg-app',
      source: {
        case: 'database',
        value: {
          type: BackupDatabaseType.POSTGRES,
          name: 'app',
          host: '127.0.0.1',
          port: 5432,
          username: 'backup',
          hasPassword: true,
        },
      },
    },
  ],
});

interface SetupOptions {
  job?: BackupJob;
  targets?: readonly ReturnType<typeof create<typeof BackupTargetSchema>>[];
  stepUpResult?: boolean | undefined;
  stepUpMock?: { run: ReturnType<typeof vi.fn> };
  onCreate?: (req: CreateBackupJobRequest) => BackupJob;
  onUpdate?: (req: UpdateBackupJobRequest) => BackupJob;
}

async function setup(opts: SetupOptions = {}) {
  const creates: CreateBackupJobRequest[] = [];
  const updates: UpdateBackupJobRequest[] = [];
  const closed: unknown[] = [];
  const dialog = { open: vi.fn(() => ({ closed: of(opts.stepUpResult) })) };

  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      listServers: () => ({
        servers: [
          create(ServerSchema, { id: 'srv-1', name: 'web-01' }),
          create(ServerSchema, { id: 'srv-2', name: 'web-02' }),
        ],
      }),
    });
    router.service(LogicalClusterService, {
      listClusters: () => ({
        clusters: [create(LogicalClusterSchema, { id: 'cls-1', name: 'shop' })],
      }),
    });
    router.service(BackupService, {
      createJob: (req) => {
        creates.push(req);
        return opts.onCreate
          ? opts.onCreate(req)
          : create(BackupJobSchema, { id: 'job-new', name: req.job?.name ?? '' });
      },
      updateJob: (req) => {
        updates.push(req);
        return opts.onUpdate
          ? opts.onUpdate(req)
          : create(BackupJobSchema, { id: req.id, version: req.version + 1, name: req.job?.name });
      },
    });
  });

  const data: JobEditorData = {
    job: opts.job,
    targets: opts.targets ?? [TARGET_1],
  };

  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: { close: (v?: unknown) => closed.push(v) } },
      { provide: ZDialog, useValue: dialog },
      ...(opts.stepUpMock ? [{ provide: StepUp, useValue: opts.stepUpMock }] : []),
    ],
  });

  const fixture = TestBed.createComponent(JobEditorDialog);
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const save = () => buttonByText(el, T.speichern);
  const cancel = () => buttonByText(el, T.abbrechen);
  return { fixture, el, creates, updates, closed, dialog, save, cancel };
}

function fillValidCreateForm(el: HTMLElement): void {
  typeInto(el.querySelector<HTMLInputElement>('#bj-name')!, 'db-nightly');
  typeInto(el.querySelector<HTMLSelectElement>('#bj-server')!, 'srv-1');
  typeInto(el.querySelector<HTMLInputElement>('[data-testid="backup-source-0"] input[id^="bs-path-"]')!, '/var/lib/data');
}

describe('JobEditorDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  describe('updateJob with StepUp', () => {
    it('retries updateJob once after a fresh MFA challenge succeeds', async () => {
      let attempt = 0;
      const { fixture, updates, closed, dialog, save } = await setup({
        job: SERVER_JOB,
        stepUpResult: true,
        onUpdate: (req) => {
          attempt++;
          if (attempt === 1) {
            throw FRESH_MFA;
          }
          return create(BackupJobSchema, { id: req.id, version: 4, name: req.job?.name });
        },
      });

      save().click();
      await settle(fixture, 6);

      expect(dialog.open).toHaveBeenCalledTimes(1);
      expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
      expect(updates).toHaveLength(2);
      expect(updates[0].id).toBe('job-1');
      expect(updates[0].version).toBe(3);
      expect(updates[1].id).toBe('job-1');
      expect(updates[1].version).toBe(3);
      expect(updates[1].job?.name).toBe('web-nightly');
      expect(closed).toHaveLength(1);
      expect((closed[0] as BackupJob).version).toBe(4);
    });

    it.each([undefined, false])(
      'suppresses error display and keeps dialog open when StepUp closes with %s',
      async (stepUpResult) => {
        const { fixture, el, updates, closed, dialog, save } = await setup({
          job: SERVER_JOB,
          stepUpResult,
          onUpdate: () => {
            throw FRESH_MFA;
          },
        });

        save().click();
        await settle(fixture, 6);

        expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
        expect(updates).toHaveLength(1);
        expect(closed).toEqual([]);
        expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
        expect(el.textContent).not.toContain(E.fehler);
        expect(el.textContent).not.toContain(F.keineBerechtigung);
      },
    );

    it('suppresses error alert when StepUp rejects with StepUpCanceledError', async () => {
      const stepUpMock = { run: vi.fn(() => Promise.reject(new StepUpCanceledError())) };
      const { fixture, el, updates, closed, save } = await setup({
        job: SERVER_JOB,
        stepUpMock,
      });

      save().click();
      await settle(fixture, 6);

      expect(stepUpMock.run).toHaveBeenCalledTimes(1);
      expect(updates).toEqual([]);
      expect(closed).toEqual([]);
      expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
    });

    it('does not loop when the retried updateJob still requires fresh MFA', async () => {
      const { fixture, el, updates, closed, dialog, save } = await setup({
        job: SERVER_JOB,
        stepUpResult: true,
        onUpdate: () => {
          throw FRESH_MFA;
        },
      });

      save().click();
      await settle(fixture, 6);

      expect(dialog.open).toHaveBeenCalledTimes(1);
      expect(updates).toHaveLength(2);
      expect(closed).toEqual([]);
      expect(el.textContent).toContain(F.keineBerechtigung);
    });
  });

  describe('create vs edit flows', () => {
    it('auto-selects a single target and calls createJob directly without StepUp', async () => {
      const stepUpMock = { run: vi.fn(<R>(fn: () => Promise<R>) => fn()) };
      const { fixture, el, creates, updates, closed, save } = await setup({
        targets: [TARGET_1],
        stepUpMock,
      });

      expect(el.textContent).toContain(E.neuTitel);
      expect(el.querySelector<HTMLSelectElement>('#bj-target')!.value).toBe('tgt-1');

      fillValidCreateForm(el);
      typeInto(el.querySelector<HTMLInputElement>('#bj-desc')!, 'Nightly files');
      await settle(fixture);

      save().click();
      await settle(fixture, 6);

      expect(stepUpMock.run).not.toHaveBeenCalled();
      expect(updates).toEqual([]);
      expect(creates).toHaveLength(1);
      expect(creates[0].job).toMatchObject({
        name: 'db-nightly',
        description: 'Nightly files',
        enabled: true,
        targetId: 'tgt-1',
        serverId: 'srv-1',
        clusterId: '',
        clusterRole: '',
        engine: 'auto',
        schedule: '0 3 * * *',
        timezone: 'Europe/Berlin',
        restoreTestEnabled: false,
        restoreTestSchedule: '',
      });
      expect(creates[0].job?.sources).toHaveLength(1);
      expect(creates[0].job?.sources[0].label).toBe('dir:/var/lib/data');
      expect(closed).toHaveLength(1);
    });

    it('leaves target empty when multiple targets are available', async () => {
      const { fixture, el, creates, save } = await setup({ targets: [TARGET_1, TARGET_2] });

      expect(el.querySelector<HTMLSelectElement>('#bj-target')!.value).toBe('');
      fillValidCreateForm(el);
      await settle(fixture);
      save().click();
      await settle(fixture);

      expect(creates).toEqual([]);
      expect(el.textContent).toContain(E.ungueltig.ziel);
    });

    it('pre-populates an existing cluster job with custom timezone and cron', async () => {
      const clusterJob = create(BackupJobSchema, {
        id: 'job-c',
        version: 7,
        name: 'shop-cluster',
        enabled: false,
        targetId: 'tgt-2',
        clusterId: 'cls-1',
        clusterRole: 'db',
        engine: 'builtin',
        schedule: '15 2 * * *',
        timezone: 'Asia/Tokyo',
        sources: [
          {
            label: 'mysql-main',
            source: {
              case: 'database',
              value: {
                type: BackupDatabaseType.MYSQL,
                name: 'shop',
                host: 'db.local',
                port: 3306,
                username: 'reader',
                hasPassword: true,
              },
            },
          },
        ],
        retention: { keepLast: 3, keepDaily: 0, keepWeekly: 0, keepMonthly: 0, keepYearly: 0 },
      });

      const { fixture, el, updates, save } = await setup({
        job: clusterJob,
        targets: [TARGET_1, TARGET_2],
      });

      expect(el.textContent).toContain(E.bearbeitenTitel('shop-cluster'));
      expect(el.querySelector<HTMLSelectElement>('#bj-preset')!.value).toBe('eigen');
      expect(el.querySelector<HTMLSelectElement>('#bj-tz')!.value).toBe('Asia/Tokyo');
      expect(el.querySelector<HTMLInputElement>('#bj-role')!.value).toBe('db');
      expect(el.textContent).toContain(E.passwortGespeichert);

      save().click();
      await settle(fixture, 6);

      expect(updates).toHaveLength(1);
      expect(updates[0].id).toBe('job-c');
      expect(updates[0].version).toBe(7);
      expect(updates[0].job).toMatchObject({
        serverId: '',
        clusterId: 'cls-1',
        clusterRole: 'db',
        enabled: false,
        engine: 'builtin',
        schedule: '15 2 * * *',
        timezone: 'Asia/Tokyo',
      });
    });

    it('closes without saving when cancel is clicked', async () => {
      const { fixture, creates, updates, closed, cancel } = await setup({ job: SERVER_JOB });

      cancel().click();
      await settle(fixture);

      expect(closed).toEqual([undefined]);
      expect(creates).toEqual([]);
      expect(updates).toEqual([]);
    });
  });

  describe('validation and dynamic fields', () => {
    it('blocks submit and shows errors for invalid name, server, path, and cron', async () => {
      const { fixture, el, creates, save } = await setup();

      typeInto(el.querySelector<HTMLInputElement>('#bj-name')!, 'bad name!');
      typeInto(
        el.querySelector<HTMLInputElement>('[data-testid="backup-source-0"] input[id^="bs-path-"]')!,
        'relative/path',
      );
      typeInto(el.querySelector<HTMLInputElement>('#bj-cron')!, '99 99 * * *');
      await settle(fixture);

      save().click();
      await settle(fixture);

      expect(creates).toEqual([]);
      expect(el.textContent).toContain(E.ungueltig.name);
      expect(el.textContent).toContain(E.ungueltig.server);
      expect(el.textContent).toContain(E.ungueltig.pfad);
      expect(el.textContent).toContain(E.ungueltig.cron);
    });

    it('validates cluster scope and role pattern when switched to cluster', async () => {
      const { fixture, el, creates, save } = await setup();

      buttonByText(el, E.bereichOptionen['cluster']).click();
      await settle(fixture);

      typeInto(el.querySelector<HTMLInputElement>('#bj-name')!, 'cluster-job');
      typeInto(el.querySelector<HTMLInputElement>('#bj-role')!, 'INVALID ROLE!');
      typeInto(
        el.querySelector<HTMLInputElement>('[data-testid="backup-source-0"] input[id^="bs-path-"]')!,
        '/srv/data',
      );
      await settle(fixture);

      save().click();
      await settle(fixture);

      expect(creates).toEqual([]);
      expect(el.textContent).toContain(E.ungueltig.cluster);
      expect(el.textContent).toContain(E.ungueltig.rolle);

      typeInto(el.querySelector<HTMLSelectElement>('#bj-cluster')!, 'cls-1');
      typeInto(el.querySelector<HTMLInputElement>('#bj-role')!, 'primary');
      await settle(fixture);

      save().click();
      await settle(fixture, 6);

      expect(creates).toHaveLength(1);
      expect(creates[0].job).toMatchObject({
        serverId: '',
        clusterId: 'cls-1',
        clusterRole: 'primary',
      });
    });

    it('validates adding/removing sources, duplicate labels, and database fields', async () => {
      const { fixture, el, creates, save } = await setup();

      // Remove the initial directory row -> requires at least one source.
      el.querySelector<HTMLButtonElement>('[data-testid="backup-source-0"] button')!.click();
      await settle(fixture);
      save().click();
      await settle(fixture);
      expect(el.textContent).toContain(E.ungueltig.quellen);

      // Add a database row and verify invalid port/db name handling.
      buttonByText(el, E.quelleDatenbank).click();
      await settle(fixture);
      const fs = el.querySelector<HTMLElement>('[data-testid="backup-source-0"]')!;
      typeInto(fs.querySelector<HTMLSelectElement>('select[id^="bs-type-"]')!, 'mariadb');
      typeInto(fs.querySelector<HTMLInputElement>('input[id^="bs-db-"]')!, 'shop');
      typeInto(fs.querySelector<HTMLInputElement>('input[id^="bs-port-"]')!, '99999');
      await settle(fixture);
      save().click();
      await settle(fixture);
      expect(el.textContent).toContain(E.ungueltig.port);

      typeInto(fs.querySelector<HTMLInputElement>('input[id^="bs-port-"]')!, '3307');
      typeInto(fs.querySelector<HTMLInputElement>('input[id^="bs-pw-"]')!, 'secret-pw');
      typeInto(el.querySelector<HTMLInputElement>('#bj-name')!, 'db-only');
      typeInto(el.querySelector<HTMLSelectElement>('#bj-server')!, 'srv-1');
      await settle(fixture);

      save().click();
      await settle(fixture, 6);
      expect(creates).toHaveLength(1);
      expect(creates[0].job?.sources[0]).toMatchObject({
        label: 'mariadb:shop',
        source: {
          case: 'database',
          value: {
            type: BackupDatabaseType.MARIADB,
            name: 'shop',
            port: 3307,
            password: 'secret-pw',
          },
        },
      });
    });

    it('rejects duplicate source labels', async () => {
      const { fixture, el, creates, save } = await setup();

      buttonByText(el, E.quelleVerzeichnis).click();
      await settle(fixture);
      typeInto(el.querySelector<HTMLInputElement>('#bj-name')!, 'dup-labels');
      typeInto(el.querySelector<HTMLSelectElement>('#bj-server')!, 'srv-1');
      typeInto(
        el.querySelector<HTMLInputElement>('[data-testid="backup-source-0"] input[id^="bs-path-"]')!,
        '/srv/app',
      );
      typeInto(
        el.querySelector<HTMLInputElement>('[data-testid="backup-source-1"] input[id^="bs-path-"]')!,
        '/srv/app',
      );
      await settle(fixture);

      save().click();
      await settle(fixture);

      expect(creates).toEqual([]);
      expect(el.textContent).toContain(E.ungueltig.bezeichnung);
    });

    it('validates retention bounds, empty coercion, presets, and restore test cron', async () => {
      const { fixture, el, creates, save } = await setup();

      fillValidCreateForm(el);
      typeInto(el.querySelector<HTMLInputElement>('#bj-ret-keepLast')!, 'abc');
      await settle(fixture);
      save().click();
      await settle(fixture);
      expect(creates).toEqual([]);
      expect(el.textContent).toContain(E.ungueltig.aufbewahrung(10000));

      typeInto(el.querySelector<HTMLInputElement>('#bj-ret-keepLast')!, '');
      typeInto(el.querySelector<HTMLSelectElement>('#bj-preset')!, 'woechentlich');
      typeInto(el.querySelector<HTMLSelectElement>('#bj-preset')!, 'eigen');
      await settle(fixture);
      expect(el.querySelector<HTMLInputElement>('#bj-cron')!.value).toBe('0 3 * * 0');

      el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!.click();
      await settle(fixture);
      typeInto(el.querySelector<HTMLSelectElement>('#bj-test-preset')!, 'monatlichTest');
      await settle(fixture);
      expect(el.querySelector<HTMLInputElement>('#bj-test-cron')!.value).toBe('0 5 1 * *');

      typeInto(el.querySelector<HTMLInputElement>('#bj-test-cron')!, 'not-a-cron');
      await settle(fixture);
      save().click();
      await settle(fixture);
      expect(creates).toEqual([]);
      expect(el.textContent).toContain(E.ungueltig.cron);

      typeInto(el.querySelector<HTMLInputElement>('#bj-test-cron')!, '0 5 1 * *');
      await settle(fixture);
      save().click();
      await settle(fixture, 6);
      expect(creates).toHaveLength(1);
      expect(creates[0].job?.retention?.keepLast).toBe(0);
      expect(creates[0].job?.restoreTestEnabled).toBe(true);
      expect(creates[0].job?.restoreTestSchedule).toBe('0 5 1 * *');
    });
  });

  describe('RBAC and API errors', () => {
    it('shows PermissionDenied without triggering StepUp for non-MFA authorization errors', async () => {
      const { fixture, el, dialog, closed, save } = await setup({
        job: SERVER_JOB,
        onUpdate: () => {
          throw new ConnectError('requires operator role', Code.PermissionDenied);
        },
      });

      save().click();
      await settle(fixture, 6);

      expect(dialog.open).not.toHaveBeenCalled();
      expect(closed).toEqual([]);
      expect(el.textContent).toContain(F.keineBerechtigung);
      expect(el.textContent).toContain('requires operator role');
    });

    it('shows conflict error alert when createJob fails with AlreadyExists', async () => {
      const { fixture, el, closed, save } = await setup({
        onCreate: () => {
          throw new ConnectError('name already exists', Code.AlreadyExists);
        },
      });

      fillValidCreateForm(el);
      await settle(fixture);
      save().click();
      await settle(fixture, 6);

      expect(closed).toEqual([]);
      expect(el.textContent).toContain(F.konflikt);
      expect(el.textContent).toContain('name already exists');
      expect(save().disabled).toBe(false);
    });
  });
});
