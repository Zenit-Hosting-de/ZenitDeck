import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { SSHKeyLibraryService } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  LogicalClusterSchema,
  LogicalClusterService,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { JobEventKind, JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { testEvent, testJob } from '../updates/testing';
import { AssignDialog, type AssignDialogData } from './assign-dialog';
import { fromTargetMessage, type AssignParams, type CreateKeyParams } from './ssh-keys-api';
import { KeyDialog } from './key-dialog';
import { SshKeysPage } from './ssh-keys-page';
import { testAssignment, testKey } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.sshKeys;

interface Setup {
  role?: Role;
  keyParams?: CreateKeyParams;
  assignParams?: AssignParams;
  confirm?: boolean;
  autoSync?: boolean;
}

async function setup(options: Setup = {}) {
  const calls: Record<string, unknown>[] = [];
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
      return { closed: of(undefined) };
    }),
  };
  const now = Date.now();
  const transport = createRouterTransport((router) => {
    router.service(SSHKeyLibraryService, {
      listKeys: (req) => {
        calls.push({ listKeys: req.includeExpired });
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
        return {
          assignments: [
            testAssignment(),
            testAssignment({ targetName: 'prod', unixUser: 'ops' }, { kind: 'cluster', id: 'c1' }),
          ],
        };
      },
      createKey: (req) => {
        calls.push({ createKey: req.name, owner: req.ownerUserId });
        return { key: testKey({ name: req.name }) };
      },
      deleteKey: (req) => {
        calls.push({ deleteKey: req.id });
        return { jobIds: ['job-d'] };
      },
      assignKey: (req) => {
        calls.push({
          assign: req.keyId,
          target: fromTargetMessage(req.target),
          user: req.unixUser,
        });
        return { jobId: options.autoSync === false ? '' : 'job-a' };
      },
      unassignKey: (req) => {
        calls.push({
          unassign: req.keyId,
          target: fromTargetMessage(req.target),
          user: req.unixUser,
        });
        return { jobId: 'job-u' };
      },
      sync: (req) => {
        calls.push({ sync: fromTargetMessage(req.target), users: req.unixUsers });
        return { jobId: 'job-s' };
      },
    });
    router.service(ServerService, {
      listServers: () => ({ servers: [create(ServerSchema, { id: 'srv-1', name: 'web-01' })] }),
    });
    router.service(LogicalClusterService, {
      listClusters: () => ({
        clusters: [create(LogicalClusterSchema, { id: 'c1', name: 'prod' })],
      }),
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
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { id: 'u1', username: 'ada', role: options.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(SshKeysPage);
  await settle(fixture);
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

  it('hides all write actions for the readonly role', async () => {
    const { el } = await setup({ role: Role.READONLY });
    expect(el.querySelector('[data-testid="action-add-key"]')).toBeNull();
    expect(el.querySelector('[data-testid="action-assign"]')).toBeNull();
    expect(byLabel(el, T.aktionLoeschen('ada-laptop'))).toBeNull();
    expect(byLabel(el, T.aktionAbgleichen('web-01', 'deploy'))).toBeNull();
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
});
