import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { SSHKeyLibraryService, type SSHKey, type SSHKeyAssignment } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  LogicalClusterSchema,
  LogicalClusterService,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { JobEventKind, JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { accountPermissions } from '../accounts/accounts-permissions';
import { testEvent, testJob } from '../updates/testing';
import { AssignDialog, type AssignDialogData } from './assign-dialog';
import { fromTargetMessage, type AssignParams, type CreateKeyParams } from './ssh-keys-api';
import { KeyDialog } from './key-dialog';
import { SshKeysPage } from './ssh-keys-page';
import { DEFAULT_SSH_KEYS_SETTINGS, SSH_KEYS_SETTINGS } from './ssh-keys-settings';
import { testAssignment, testKey } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.sshKeys;

const FRESH = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);

interface Setup {
  role?: Role;
  keyParams?: CreateKeyParams;
  assignParams?: AssignParams;
  confirm?: boolean;
  autoSync?: boolean;
  stepUp?: boolean | undefined;
  stepUpOverride?: { run: ReturnType<typeof vi.fn> };
  keys?: SSHKey[];
  assignments?: SSHKeyAssignment[];
  keysErrors?: ConnectError[];
  assignmentsErrors?: ConnectError[];
  createErrors?: ConnectError[];
  deleteErrors?: ConnectError[];
  deleteJobIds?: string[];
  assignErrors?: ConnectError[];
  unassignErrors?: ConnectError[];
  syncErrors?: ConnectError[];
  syncJobId?: string;
  servers?: { id: string; name: string }[];
  clusters?: { id: string; name: string }[];
  serversError?: ConnectError;
  clustersError?: ConnectError;
  refreshMs?: number;
  skipSettle?: boolean;
}

async function setup(options: Setup = {}) {
  const calls: Record<string, unknown>[] = [];
  const keysErrors = [...(options.keysErrors ?? [])];
  const assignmentsErrors = [...(options.assignmentsErrors ?? [])];
  const createErrors = [...(options.createErrors ?? [])];
  const deleteErrors = [...(options.deleteErrors ?? [])];
  const assignErrors = [...(options.assignErrors ?? [])];
  const unassignErrors = [...(options.unassignErrors ?? [])];
  const syncErrors = [...(options.syncErrors ?? [])];
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(options.confirm ?? true)),
    open: vi.fn((component: unknown, config?: { data?: unknown }) => {
      calls.push({ dialog: component, data: config?.data });
      if (component === KeyDialog) {
        return { closed: of(options.keyParams) };
      }
      if (component === AssignDialog) {
        return { closed: of(options.assignParams) };
      }
      if (component === StepUpDialog) {
        return { closed: of(options.stepUp) };
      }
      return { closed: of(undefined) };
    }),
  };
  const now = Date.now();
  const transport = createRouterTransport((router) => {
    router.service(SSHKeyLibraryService, {
      listKeys: (req) => {
        calls.push({ listKeys: req.includeExpired });
        const err = keysErrors.shift();
        if (err) {
          throw err;
        }
        if (options.keys) {
          return { keys: options.keys };
        }
        const keys = [
          testKey({ id: 'key-1', name: 'ada-laptop', assignmentCount: 2 }),
          testKey({
            id: 'key-2',
            name: 'ci-runner',
            fingerprint: 'SHA256:ci',
            ownerUsername: '',
            expiresAt: timestampFromDate(new Date(now + 3 * 86_400_000)),
            assignmentCount: 0,
          }),
        ];
        if (req.includeExpired) {
          keys.push(
            testKey({ id: 'key-3', name: 'old', fingerprint: 'SHA256:old', expired: true }),
          );
        }
        return { keys };
      },
      listAssignments: (req) => {
        calls.push({ listAssignments: req.keyId });
        const err = assignmentsErrors.shift();
        if (err) {
          throw err;
        }
        return {
          assignments: options.assignments ?? [
            testAssignment(),
            testAssignment({ targetName: 'prod', unixUser: 'ops' }, { kind: 'cluster', id: 'c1' }),
          ],
        };
      },
      createKey: (req) => {
        calls.push({ createKey: req.name, owner: req.ownerUserId });
        const err = createErrors.shift();
        if (err) {
          throw err;
        }
        return { key: testKey({ name: req.name }) };
      },
      deleteKey: (req) => {
        calls.push({ deleteKey: req.id });
        const err = deleteErrors.shift();
        if (err) {
          throw err;
        }
        return { jobIds: options.deleteJobIds ?? ['job-d'] };
      },
      assignKey: (req) => {
        calls.push({
          assign: req.keyId,
          target: fromTargetMessage(req.target),
          user: req.unixUser,
        });
        const err = assignErrors.shift();
        if (err) {
          throw err;
        }
        return { jobId: options.autoSync === false ? '' : 'job-a' };
      },
      unassignKey: (req) => {
        calls.push({
          unassign: req.keyId,
          target: fromTargetMessage(req.target),
          user: req.unixUser,
        });
        const err = unassignErrors.shift();
        if (err) {
          throw err;
        }
        return { jobId: 'job-u' };
      },
      sync: (req) => {
        calls.push({ sync: fromTargetMessage(req.target), users: req.unixUsers });
        const err = syncErrors.shift();
        if (err) {
          throw err;
        }
        return { jobId: options.syncJobId ?? 'job-s' };
      },
    });
    router.service(ServerService, {
      listServers: () => {
        if (options.serversError) {
          throw options.serversError;
        }
        return {
          servers: (options.servers ?? [{ id: 'srv-1', name: 'web-01' }]).map((s) =>
            create(ServerSchema, s),
          ),
        };
      },
    });
    router.service(LogicalClusterService, {
      listClusters: () => {
        if (options.clustersError) {
          throw options.clustersError;
        }
        return {
          clusters: (options.clusters ?? [{ id: 'c1', name: 'prod' }]).map((c) =>
            create(LogicalClusterSchema, c),
          ),
        };
      },
    });
    router.service(UpdateService, {
      getJob: (req) => ({ job: testJob({ id: req.jobId, kind: 'accounts.ssh_keys.sync' }) }),
      async *watchJob(req) {
        calls.push({ watch: req.jobId });
        yield testEvent(1, { jobId: req.jobId, kind: JobEventKind.LOG, message: 'web-01: ok' });
        yield testEvent(2, {
          jobId: req.jobId,
          kind: JobEventKind.STATE,
          state: JobState.SUCCEEDED,
          message: '',
        });
      },
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      {
        provide: SSH_KEYS_SETTINGS,
        useValue: { ...DEFAULT_SSH_KEYS_SETTINGS, refreshMs: options.refreshMs ?? 0 },
      },
      ...(options.stepUpOverride ? [{ provide: StepUp, useValue: options.stepUpOverride }] : []),
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { id: 'u1', username: 'ada', role: options.role ?? Role.ADMIN }),
  );
  const fixture = TestBed.createComponent(SshKeysPage);
  if (!options.skipSettle) {
    await settle(fixture);
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

const texts = (el: HTMLElement, id: string) =>
  [...el.querySelectorAll(`[data-testid="${id}"]`)].map((n) => n.textContent?.trim());
const byLabel = (el: HTMLElement, label: string) =>
  el.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);

describe('SshKeysPage', () => {
  it('lists keys with owner, fingerprint and expiry, and the assignments', async () => {
    const { el } = await setup();
    expect(texts(el, 'key-name')).toEqual(['ada-laptop', 'ci-runner']);
    expect(texts(el, 'key-expiry')).toEqual([T.ablauf.nie, T.ablauf.bald('in 3 Tagen')]);
    const rows = el.querySelectorAll('[data-testid="key-row"]');
    expect(rows[0].textContent).toContain('ada');
    expect(rows[0].textContent).toContain('ssh-ed25519 (256 Bit)');
    expect(rows[1].textContent).toContain(T.ohneBesitzer);
    expect(texts(el, 'assignment-target')).toEqual(['prod', 'web-01']);
    expect(texts(el, 'assignment-user')).toEqual(['ops', 'deploy']);
  });

  it('shows expired keys on demand', async () => {
    const { fixture, el, calls } = await setup();
    el.querySelector<HTMLInputElement>('z-toggle input')!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ listKeys: true });
    expect(texts(el, 'key-expiry')).toContain(T.ablauf.abgelaufen);
  });

  it('filters the assignments by key', async () => {
    const { fixture, el, calls } = await setup();
    byLabel(el, T.aktionZuweisungen('ada-laptop'))!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ listAssignments: 'key-1' });
    expect(el.querySelector<HTMLSelectElement>('#assignment-key-filter')!.value).toBe('key-1');
  });

  it.each([
    { name: 'READONLY', role: Role.READONLY },
    { name: 'OPERATOR', role: Role.OPERATOR },
    { name: 'UNSPECIFIED', role: Role.UNSPECIFIED },
  ])('restricts manageKeys and hides all mutating actions for role $name', async ({ role }) => {
    expect(accountPermissions(role).manageKeys).toBe(false);
    const { el } = await setup({ role });
    expect(el.querySelector('[data-testid="action-add-key"]')).toBeNull();
    expect(el.querySelector('[data-testid="action-assign"]')).toBeNull();
    expect(byLabel(el, T.aktionZuweisen('ada-laptop'))).toBeNull();
    expect(byLabel(el, T.aktionLoeschen('ada-laptop'))).toBeNull();
    expect(byLabel(el, T.aktionAbgleichen('web-01', 'deploy'))).toBeNull();
    expect(byLabel(el, T.aktionAbgleichen('prod', 'ops'))).toBeNull();
    expect(byLabel(el, T.aktionEntfernen('ada-laptop', 'web-01'))).toBeNull();
  });

  it('shows all mutating actions only for Role.ADMIN and hides assign for expired keys', async () => {
    expect(accountPermissions(Role.ADMIN).manageKeys).toBe(true);
    const { fixture, el } = await setup({ role: Role.ADMIN });
    expect(el.querySelector('[data-testid="action-add-key"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="action-assign"]')).not.toBeNull();
    expect(byLabel(el, T.aktionZuweisen('ada-laptop'))).not.toBeNull();
    expect(byLabel(el, T.aktionLoeschen('ada-laptop'))).not.toBeNull();
    expect(byLabel(el, T.aktionAbgleichen('web-01', 'deploy'))).not.toBeNull();
    expect(byLabel(el, T.aktionEntfernen('ada-laptop', 'web-01'))).not.toBeNull();

    el.querySelector<HTMLInputElement>('z-toggle input')!.click();
    await settle(fixture);
    expect(byLabel(el, T.aktionZuweisen('old'))).toBeNull();
    expect(byLabel(el, T.aktionLoeschen('old'))).not.toBeNull();
  });

  it('adds a key', async () => {
    const { fixture, el, calls, toast } = await setup({
      keyParams: { name: 'bob', ownerUserId: 'u1', publicKey: 'ssh-ed25519 X', comment: '' },
    });
    el.querySelector<HTMLButtonElement>('[data-testid="action-add-key"]')!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ dialog: KeyDialog, data: { currentUserId: 'u1' } });
    expect(calls).toContainEqual({ createKey: 'bob', owner: 'u1' });
    expect(toast.success).toHaveBeenCalledWith(T.angelegt('bob'));
  });

  it('assigns a key and follows the sync job', async () => {
    const { fixture, el, calls, toast } = await setup({
      assignParams: { keyId: 'key-2', target: { kind: 'server', id: 'srv-1' }, unixUser: 'deploy' },
    });
    byLabel(el, T.aktionZuweisen('ci-runner'))!.click();
    await settle(fixture);
    const opened = calls.find((c) => c['dialog'] === AssignDialog) as { data: AssignDialogData };
    expect(opened.data.keyId).toBe('key-2');
    expect(opened.data.servers).toEqual([{ id: 'srv-1', name: 'web-01' }]);
    expect(opened.data.clusters).toEqual([{ id: 'c1', name: 'prod' }]);
    expect(calls).toContainEqual({
      assign: 'key-2',
      target: { kind: 'server', id: 'srv-1' },
      user: 'deploy',
    });
    expect(toast.success).toHaveBeenCalledWith(T.zugewiesen);
    await settle(fixture);
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
    expect(calls).toContainEqual({ watch: 'job-a' });
  });

  it('says so when the panel started no sync', async () => {
    const { fixture, el, toast } = await setup({
      autoSync: false,
      assignParams: { keyId: 'key-1', target: { kind: 'cluster', id: 'c1' }, unixUser: 'ops' },
    });
    el.querySelector<HTMLButtonElement>('[data-testid="action-assign"]')!.click();
    await settle(fixture);
    expect(toast.success).toHaveBeenCalledWith(T.ohneAbgleich, { title: T.zugewiesen });
    expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();
  });

  it('syncs one assignment target for its user', async () => {
    const { fixture, el, calls } = await setup();
    byLabel(el, T.aktionAbgleichen('prod', 'ops'))!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ sync: { kind: 'cluster', id: 'c1' }, users: ['ops'] });
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
  });

  it('ignores an empty jobId returned from sync without opening JobProgress', async () => {
    const { fixture, el, calls, toast } = await setup({ syncJobId: '' });
    byLabel(el, T.aktionAbgleichen('prod', 'ops'))!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ sync: { kind: 'cluster', id: 'c1' }, users: ['ops'] });
    expect(calls.some((c) => 'watch' in c)).toBe(false);
    expect(
      (fixture.componentInstance as unknown as { activeJob(): string | undefined }).activeJob(),
    ).toBeUndefined();
    expect(
      (fixture.componentInstance as unknown as { busy(): string | undefined }).busy(),
    ).toBeUndefined();
    expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('removes an assignment after confirmation', async () => {
    const { fixture, el, calls, dialog } = await setup();
    byLabel(el, T.aktionEntfernen('ada-laptop', 'web-01'))!.click();
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalled();
    expect(calls).toContainEqual({
      unassign: 'key-1',
      target: { kind: 'server', id: 'srv-1' },
      user: 'deploy',
    });
  });

  it('deletes a key only with the typed name', async () => {
    const { fixture, el, calls, dialog } = await setup();
    byLabel(el, T.aktionLoeschen('ada-laptop'))!.click();
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ requireText: 'ada-laptop', danger: true }),
    );
    expect(calls).toContainEqual({ deleteKey: 'key-1' });
  });

  it('keeps the key when the deletion is not confirmed', async () => {
    const { fixture, el, calls } = await setup({ confirm: false });
    byLabel(el, T.aktionLoeschen('ada-laptop'))!.click();
    await settle(fixture);
    expect(calls.some((c) => 'deleteKey' in c)).toBe(false);
  });

  it.each([
    {
      name: 'createKey',
      setupOpts: {
        keyParams: { name: 'bob', ownerUserId: 'u1', publicKey: 'ssh-ed25519 X', comment: '' },
        createErrors: [FRESH],
      },
      trigger: (el: HTMLElement) => el.querySelector<HTMLButtonElement>('[data-testid="action-add-key"]')!.click(),
      callKey: 'createKey',
    },
    {
      name: 'deleteKey',
      setupOpts: { deleteErrors: [FRESH] },
      trigger: (el: HTMLElement) => byLabel(el, T.aktionLoeschen('ada-laptop'))!.click(),
      callKey: 'deleteKey',
    },
    {
      name: 'assignKey',
      setupOpts: {
        assignParams: { keyId: 'key-2', target: { kind: 'server' as const, id: 'srv-1' }, unixUser: 'deploy' },
        assignErrors: [FRESH],
      },
      trigger: (el: HTMLElement) => byLabel(el, T.aktionZuweisen('ci-runner'))!.click(),
      callKey: 'assign',
    },
    {
      name: 'unassignKey',
      setupOpts: { unassignErrors: [FRESH] },
      trigger: (el: HTMLElement) => byLabel(el, T.aktionEntfernen('ada-laptop', 'web-01'))!.click(),
      callKey: 'unassign',
    },
    {
      name: 'sync',
      setupOpts: { syncErrors: [FRESH] },
      trigger: (el: HTMLElement) => byLabel(el, T.aktionAbgleichen('prod', 'ops'))!.click(),
      callKey: 'sync',
    },
  ])('$name prompts Step-Up and suppresses red error toast on cancel', async ({ setupOpts, trigger, callKey }) => {
    const retried = await setup({ ...setupOpts, stepUp: true });
    trigger(retried.el);
    await settle(retried.fixture);
    expect(retried.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(retried.calls.filter((c) => callKey in c)).toHaveLength(2);
    expect(retried.toast.error).not.toHaveBeenCalled();

    TestBed.resetTestingModule();

    const canceled = await setup({ ...setupOpts, stepUp: false });
    trigger(canceled.el);
    await settle(canceled.fixture);
    expect(canceled.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(canceled.calls.filter((c) => callKey in c)).toHaveLength(1);
    expect(canceled.toast.error).not.toHaveBeenCalled();
    expect(canceled.el.querySelector('[data-testid="job-progress"]')).toBeNull();
    expect(
      (canceled.fixture.componentInstance as unknown as { busy(): string | undefined }).busy(),
    ).toBeUndefined();
  });

  it('wraps sync() in stepUp.run, handles direct StepUpCanceledError, and reports non-MFA sync errors', async () => {
    const stepUpOverride = { run: vi.fn().mockRejectedValue(new StepUpCanceledError()) };
    const canceled = await setup({ stepUpOverride });
    byLabel(canceled.el, T.aktionAbgleichen('prod', 'ops'))!.click();
    await settle(canceled.fixture);
    expect(stepUpOverride.run).toHaveBeenCalledTimes(1);
    expect(canceled.calls.some((c) => 'sync' in c)).toBe(false);
    expect(canceled.toast.error).not.toHaveBeenCalled();
    expect(canceled.el.querySelector('[data-testid="job-progress"]')).toBeNull();

    TestBed.resetTestingModule();

    const failed = await setup({
      syncErrors: [new ConnectError('agent offline', Code.Unavailable)],
    });
    byLabel(failed.el, T.aktionAbgleichen('prod', 'ops'))!.click();
    await settle(failed.fixture);
    expect(failed.toast.error).toHaveBeenCalledWith(TEXTE.accounts.fehler.offline, {
      title: T.abgleichFehler,
    });
    expect(failed.el.querySelector('[data-testid="job-progress"]')).toBeNull();
  });

  it('clears keyFilter when deleting the filtered key and handles empty jobIds', async () => {
    const { fixture, el, calls, toast } = await setup({ deleteJobIds: [] });
    byLabel(el, T.aktionZuweisungen('ada-laptop'))!.click();
    await settle(fixture);
    expect(el.querySelector<HTMLSelectElement>('#assignment-key-filter')!.value).toBe('key-1');

    byLabel(el, T.aktionLoeschen('ada-laptop'))!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ deleteKey: 'key-1' });
    expect(toast.success).toHaveBeenCalledWith(T.geloescht('ada-laptop'));
    expect(el.querySelector<HTMLSelectElement>('#assignment-key-filter')!.value).toBe('');
    expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();
  });

  it('ignores canceled addKey, assign, and unassign flows', async () => {
    const { fixture, el, calls } = await setup({ confirm: false });
    el.querySelector<HTMLButtonElement>('[data-testid="action-add-key"]')!.click();
    await settle(fixture);
    el.querySelector<HTMLButtonElement>('[data-testid="action-assign"]')!.click();
    await settle(fixture);
    byLabel(el, T.aktionEntfernen('ada-laptop', 'web-01'))!.click();
    await settle(fixture);
    expect(calls.some((c) => 'createKey' in c)).toBe(false);
    expect(calls.some((c) => 'assign' in c)).toBe(false);
    expect(calls.some((c) => 'unassign' in c)).toBe(false);
  });

  it('sorts target options alphabetically and passes undefined when target lookups fail', async () => {
    const sorted = await setup({
      servers: [
        { id: 'srv-2', name: 'zeta' },
        { id: 'srv-1', name: 'alpha' },
      ],
      clusters: [
        { id: 'c2', name: 'staging' },
        { id: 'c1', name: 'prod' },
      ],
    });
    sorted.el.querySelector<HTMLButtonElement>('[data-testid="action-assign"]')!.click();
    await settle(sorted.fixture);
    const okData = (
      sorted.calls.find((c) => c['dialog'] === AssignDialog) as { data: AssignDialogData }
    ).data;
    expect(okData.servers?.map((s) => s.name)).toEqual(['alpha', 'zeta']);
    expect(okData.clusters?.map((c) => c.name)).toEqual(['prod', 'staging']);

    TestBed.resetTestingModule();

    const failed = await setup({
      serversError: new ConnectError('servers down', Code.Unavailable),
      clustersError: new ConnectError('clusters down', Code.Unavailable),
    });
    failed.el.querySelector<HTMLButtonElement>('[data-testid="action-assign"]')!.click();
    await settle(failed.fixture);
    const errData = (
      failed.calls.find((c) => c['dialog'] === AssignDialog) as { data: AssignDialogData }
    ).data;
    expect(errData.servers).toBeUndefined();
    expect(errData.clusters).toBeUndefined();
  });

  it('reports detailed errors for createKey/assignKey and standard errors for deleteKey/unassignKey', async () => {
    const { fixture, el, toast } = await setup({
      keyParams: { name: 'bad', ownerUserId: 'u1', publicKey: 'ssh-ed25519 X', comment: '' },
      assignParams: { keyId: 'key-1', target: { kind: 'server', id: 'srv-1' }, unixUser: 'root' },
      createErrors: [new ConnectError('weak rsa key', Code.InvalidArgument)],
      assignErrors: [new ConnectError('assignment exists', Code.AlreadyExists)],
      deleteErrors: [new ConnectError('permission denied', Code.PermissionDenied)],
      unassignErrors: [new ConnectError('not found', Code.NotFound)],
    });

    el.querySelector<HTMLButtonElement>('[data-testid="action-add-key"]')!.click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(
      `${TEXTE.accounts.fehler.ungueltig} (weak rsa key)`,
      { title: T.anlegenFehler },
    );

    el.querySelector<HTMLButtonElement>('[data-testid="action-assign"]')!.click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(
      `${TEXTE.accounts.fehler.existiert} (assignment exists)`,
      { title: T.zuweisenFehler },
    );

    byLabel(el, T.aktionLoeschen('ada-laptop'))!.click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(TEXTE.accounts.fehler.keineBerechtigung, {
      title: T.loeschenFehler,
    });

    byLabel(el, T.aktionEntfernen('ada-laptop', 'web-01'))!.click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(TEXTE.accounts.fehler.nichtGefunden, {
      title: T.entfernenFehler,
    });
  });

  it('renders empty states, expired assignment badge, and gates empty-state add button to admins', async () => {
    const adminEmpty = await setup({ role: Role.ADMIN, keys: [], assignments: [] });
    expect(adminEmpty.el.textContent).toContain(T.leerTitel);
    expect(adminEmpty.el.textContent).toContain(T.zuweisungenLeerTitel);
    expect(adminEmpty.el.querySelector('[data-testid="action-assign"]')).toBeNull();
    expect(adminEmpty.el.querySelector('z-empty-state button')).not.toBeNull();

    TestBed.resetTestingModule();

    const operatorEmpty = await setup({ role: Role.OPERATOR, keys: [], assignments: [] });
    expect(operatorEmpty.el.querySelector('z-empty-state button')).toBeNull();

    TestBed.resetTestingModule();

    const expiredAssign = await setup({
      assignments: [testAssignment({ keyExpired: true })],
    });
    expect(expiredAssign.el.textContent).toContain(T.schluesselAbgelaufen);
  });

  it('shows load error alerts for keys and assignments and retries on click', async () => {
    const { fixture, el, calls } = await setup({
      keysErrors: [new ConnectError('keys offline', Code.Unavailable)],
      assignmentsErrors: [new ConnectError('assign offline', Code.Unavailable)],
    });
    expect(el.querySelector('[data-testid="keys-error"]')?.textContent).toContain(
      TEXTE.accounts.fehler.offline,
    );
    expect(el.textContent).toContain(T.zuweisungenFehler);

    const retry = [...el.querySelectorAll<HTMLButtonElement>('z-alert button')].find(
      (b) => b.textContent?.trim() === T.erneutLaden,
    )!;
    retry.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="keys-error"]')).toBeNull();
    expect(calls.filter((c) => 'listKeys' in c)).toHaveLength(2);
    expect(calls.filter((c) => 'listAssignments' in c)).toHaveLength(2);
  });

  it('filters assignments via select dropdown and reloads on jobFinished', async () => {
    const { fixture, el, calls } = await setup();
    const select = el.querySelector<HTMLSelectElement>('#assignment-key-filter')!;
    select.value = 'key-2';
    select.dispatchEvent(new Event('change'));
    await settle(fixture);
    expect(calls).toContainEqual({ listAssignments: 'key-2' });

    const beforeKeys = calls.filter((c) => 'listKeys' in c).length;
    (fixture.componentInstance as unknown as { jobFinished(): void }).jobFinished();
    await settle(fixture);
    expect(calls.filter((c) => 'listKeys' in c).length).toBeGreaterThan(beforeKeys);
  });

  it('pauses visibility polling when hidden, catches up when visible, and stops on destroy', async () => {
    const originalVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => state,
    });
    vi.useFakeTimers();
    try {
      const { fixture, calls } = await setup({ refreshMs: 30_000, skipSettle: true });
      fixture.detectChanges();
      await vi.advanceTimersByTimeAsync(10);
      const listKeysCount = () => calls.filter((c) => 'listKeys' in c).length;
      expect(listKeysCount()).toBe(1);

      await vi.advanceTimersByTimeAsync(30_000);
      expect(listKeysCount()).toBe(2);

      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(90_000);
      expect(listKeysCount()).toBe(2);

      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(10);
      expect(listKeysCount()).toBe(3);

      fixture.destroy();
      await vi.advanceTimersByTimeAsync(60_000);
      expect(listKeysCount()).toBe(3);
    } finally {
      vi.useRealTimers();
      if (originalVisibility) {
        Object.defineProperty(document, 'visibilityState', originalVisibility);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });
});
