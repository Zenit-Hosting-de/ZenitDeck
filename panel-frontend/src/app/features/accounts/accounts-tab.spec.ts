import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of, Subject } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  AccountService,
  KeySource,
  SSHKeyLibraryService,
  SudoMode,
} from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  LogicalClusterSchema,
  LogicalClusterService,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { testKey } from '../ssh-keys/testing';
import { TotpDialog } from '../updates/totp-dialog';
import { DEFAULT_ACCOUNTS_SETTINGS, ACCOUNTS_SETTINGS } from './accounts-settings';
import { AccountsTab } from './accounts-tab';
import { DeleteUserDialog, type DeleteUserChoice } from './delete-user-dialog';
import { testAuthorizedKey, testDesired, testGroup, testKeysResponse, testUser } from './testing';
import { UserDialog, type UserDialogResult } from './user-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.accounts;
const FRESH = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);

interface Setup {
  role?: Role;
  users?: ReturnType<typeof testUser>[];
  listError?: ConnectError;
  groupsError?: ConnectError;
  serverError?: ConnectError;
  createErrors?: ConnectError[];
  modifyErrors?: ConnectError[];
  sudoErrors?: ConnectError[];
  deleteErrors?: ConnectError[];
  setKeysErrors?: ConnectError[];
  userResult?: UserDialogResult | null;
  deleteChoice?: DeleteUserChoice;
  totp?: boolean;
  confirm?: boolean;
  applied?: boolean;
  tabRefreshMs?: number;
  skipSettle?: boolean;
}

async function setup(options: Setup = {}) {
  const calls: Record<string, unknown>[] = [];
  const createErrors = [...(options.createErrors ?? [])];
  const modifyErrors = [...(options.modifyErrors ?? [])];
  const sudoErrors = [...(options.sudoErrors ?? [])];
  const deleteErrors = [...(options.deleteErrors ?? [])];
  const setKeysErrors = [...(options.setKeysErrors ?? [])];
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(options.confirm ?? true)),
    open: vi.fn((component: unknown, config?: { data?: unknown }) => {
      calls.push({ dialog: component, data: config?.data });
      if (component === TotpDialog) {
        return { closed: of(options.totp ?? true) };
      }
      if (component === UserDialog) {
        return { closed: of(options.userResult) };
      }
      if (component === DeleteUserDialog) {
        return { closed: of(options.deleteChoice) };
      }
      return { closed: of(undefined) };
    }),
  };
  const transport = createRouterTransport((router) => {
    router.service(AccountService, {
      listServerUsers: (req) => {
        calls.push({ list: req.serverId, system: req.includeSystem });
        if (options.listError) {
          throw options.listError;
        }
        const users = options.users
          ? [...options.users]
          : [
              testUser(),
              testUser({ name: 'ada', uid: 1000, sudo: SudoMode.NOPASSWD, managedKeyCount: 2 }),
            ];
        if (!options.users && req.includeSystem) {
          users.push(testUser({ name: 'root', uid: 0, system: true, protected: true }));
        }
        return { users };
      },
      listServerGroups: (req) => {
        calls.push({ groups: req.serverId, system: req.includeSystem });
        if (options.groupsError) {
          throw options.groupsError;
        }
        return { groups: [testGroup('docker'), testGroup('sudo')] };
      },
      createServerUser: (req) => {
        calls.push({ create: req.name, groups: req.groups, sudo: req.sudo });
        const err = createErrors.shift();
        if (err) {
          throw err;
        }
        return { user: testUser({ name: req.name }) };
      },
      modifyServerUser: (req) => {
        calls.push({ modify: req.name, locked: req.locked, add: req.addGroups });
        const err = modifyErrors.shift();
        if (err) {
          throw err;
        }
        return { user: testUser() };
      },
      setServerSudo: (req) => {
        calls.push({ sudo: req.name, mode: req.mode });
        const err = sudoErrors.shift();
        if (err) {
          throw err;
        }
        return { mode: req.mode };
      },
      deleteServerUser: (req) => {
        calls.push({ delete: req.name, confirm: req.confirmName, home: req.removeHome });
        const err = deleteErrors.shift();
        if (err) {
          throw err;
        }
        return {};
      },
      listAuthorizedKeys: (req) => {
        calls.push({ keys: req.user });
        const managed = testAuthorizedKey({
          fingerprint: 'SHA256:srv',
          keyId: 'key-1',
          keyName: 'ada-laptop',
        });
        return testKeysResponse({
          desired: [
            testDesired(managed, [KeySource.SERVER]),
            testDesired(
              testAuthorizedKey({ fingerprint: 'SHA256:cl', keyId: 'key-2', keyName: 'ops' }),
              [KeySource.CLUSTER],
              ['c1'],
            ),
          ],
          managed: [managed],
          foreign: [
            testAuthorizedKey({
              fingerprint: 'SHA256:foreign',
              comment: 'legacy',
              keyId: '',
              publicKey: '',
            }),
          ],
          inSync: false,
        });
      },
      setAuthorizedKeys: (req) => {
        calls.push({ setKeys: req.user, keyIds: req.keyIds, inline: req.inlineKeys });
        const err = setKeysErrors.shift();
        if (err) {
          throw err;
        }
        return { desired: [], applied: options.applied ?? true, error: '' };
      },
    });
    router.service(SSHKeyLibraryService, {
      listKeys: () => ({
        keys: [
          testKey({ id: 'key-1', name: 'ada-laptop', fingerprint: 'SHA256:srv' }),
          testKey({ id: 'key-3', name: 'bob', fingerprint: 'SHA256:bob' }),
        ],
      }),
    });
    router.service(LogicalClusterService, {
      listClusters: () => ({
        clusters: [create(LogicalClusterSchema, { id: 'c1', name: 'prod' })],
      }),
    });
    router.service(ServerService, {
      getServer: (req) => {
        if (options.serverError) {
          throw options.serverError;
        }
        return { server: create(ServerSchema, { id: req.id, name: 'web-01' }) };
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
        provide: ACCOUNTS_SETTINGS,
        useValue: {
          ...DEFAULT_ACCOUNTS_SETTINGS,
          tabRefreshMs: options.tabRefreshMs ?? 0,
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(AccountsTab);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('role', options.role ?? Role.ADMIN);
  if (options.skipSettle) {
    fixture.detectChanges();
  } else {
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

const userNames = (el: HTMLElement) =>
  [...el.querySelectorAll('[data-testid="user-name"]')].map((n) => n.textContent?.trim());
const byLabel = (el: HTMLElement, label: string) =>
  el.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);

describe('AccountsTab', () => {
  it('lists the regular users by uid and shows system accounts on demand', async () => {
    const { fixture, el, calls } = await setup();
    expect(userNames(el)).toEqual(['ada', 'deploy']);
    expect(calls).toContainEqual({ list: 'srv-1', system: false });
    const ada = el.querySelectorAll('[data-testid="user-row"]')[0];
    expect(ada.textContent).toContain(T.sudo.nopasswd);
    expect(ada.textContent).toContain(T.schluesselAnzahl(2));

    el.querySelector<HTMLInputElement>(
      '[data-testid="toggle-system"] input, z-toggle input',
    )!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ list: 'srv-1', system: true });
    expect(userNames(el)).toEqual(['root', 'ada', 'deploy']);
    const root = el.querySelectorAll('[data-testid="user-row"]')[0];
    expect(root.textContent).toContain(T.geschuetzt);
    expect(byLabel(el, T.aktionBearbeiten('root'))).toBeNull();
    expect(byLabel(el, T.aktionLoeschen('root'))).toBeNull();
  });

  it.each([
    { role: Role.READONLY, create: false, edit: false },
    { role: Role.OPERATOR, create: false, edit: false },
    { role: Role.ADMIN, create: true, edit: true },
  ])('role $role: create $create, edit $edit', async ({ role, create, edit }) => {
    const { el } = await setup({ role });
    expect(!!el.querySelector('[data-testid="action-create-user"]')).toBe(create);
    expect(!!byLabel(el, T.aktionBearbeiten('deploy'))).toBe(edit);
    expect(!!byLabel(el, T.aktionLoeschen('deploy'))).toBe(edit);
    expect(byLabel(el, T.aktionSchluessel('deploy'))).not.toBeNull();
  });

  it('shows a load error with retry', async () => {
    const { el } = await setup({ listError: new ConnectError('down', Code.Unavailable) });
    const alert = el.querySelector('[data-testid="users-error"]')!;
    expect(alert.textContent).toContain(T.ladeFehlerTitel);
    expect(alert.textContent).toContain(T.fehler.offline);
  });

  it('creates a user, asking for a fresh second factor', async () => {
    const { fixture, el, calls, toast, dialog } = await setup({
      createErrors: [FRESH],
      userResult: {
        kind: 'create',
        params: {
          name: 'bob',
          shell: '',
          comment: '',
          groups: ['docker'],
          createHome: true,
          sudo: SudoMode.PASSWORD,
        },
      },
    });
    el.querySelector<HTMLButtonElement>('[data-testid="action-create-user"]')!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ groups: 'srv-1', system: true });
    const opened = calls.find((c) => c['dialog'] === UserDialog) as {
      data: { groups: unknown[]; serverName: string };
    };
    expect(opened.data.groups).toHaveLength(2);
    expect(opened.data.serverName).toBe('web-01');
    expect(dialog.open).toHaveBeenCalledWith(TotpDialog);
    expect(calls.filter((c) => c['create'] === 'bob')).toHaveLength(2);
    expect(calls).toContainEqual({ create: 'bob', groups: ['docker'], sudo: SudoMode.PASSWORD });
    expect(toast.success).toHaveBeenCalledWith(T.angelegt('bob'));
  });

  it('reports a canceled second factor', async () => {
    const { fixture, el, toast } = await setup({
      createErrors: [FRESH],
      totp: false,
      userResult: {
        kind: 'create',
        params: {
          name: 'bob',
          shell: '',
          comment: '',
          groups: [],
          createHome: true,
          sudo: SudoMode.NONE,
        },
      },
    });
    el.querySelector<HTMLButtonElement>('[data-testid="action-create-user"]')!.click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(T.fehler.zweiterFaktor, { title: T.anlegenFehler });
  });

  it('saves edits: modify first, then sudo', async () => {
    const { fixture, el, calls, toast } = await setup({
      userResult: {
        kind: 'edit',
        modify: { name: 'deploy', locked: true, addGroups: ['sudo'], removeGroups: [] },
        sudo: SudoMode.PASSWORD,
      },
    });
    byLabel(el, T.aktionBearbeiten('deploy'))!.click();
    await settle(fixture);
    const order = calls.filter((c) => 'modify' in c || 'sudo' in c);
    expect(order).toEqual([
      { modify: 'deploy', locked: true, add: ['sudo'] },
      { sudo: 'deploy', mode: SudoMode.PASSWORD },
    ]);
    expect(toast.success).toHaveBeenCalledWith(T.gespeichert('deploy'));
  });

  it('tells when an edit changed nothing', async () => {
    const { fixture, el, toast, calls } = await setup({ userResult: null });
    byLabel(el, T.aktionBearbeiten('deploy'))!.click();
    await settle(fixture);
    expect(toast.info).toHaveBeenCalledWith(T.keineAenderung);
    expect(calls.some((c) => 'modify' in c)).toBe(false);
  });

  it('deletes a user with the typed name', async () => {
    const { fixture, el, calls, toast } = await setup({
      deleteChoice: { confirmName: 'deploy', removeHome: true },
    });
    byLabel(el, T.aktionLoeschen('deploy'))!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ delete: 'deploy', confirm: 'deploy', home: true });
    expect(toast.success).toHaveBeenCalledWith(T.geloescht('deploy'));
  });

  it('does nothing when the delete dialog is dismissed', async () => {
    const { fixture, el, calls } = await setup();
    byLabel(el, T.aktionLoeschen('deploy'))!.click();
    await settle(fixture);
    expect(calls.some((c) => 'delete' in c)).toBe(false);
  });
});

describe('AccountsTab authorized keys', () => {
  it('shows managed keys with origin, foreign keys read-only, and adds a library key', async () => {
    const { fixture, el, calls, toast } = await setup({ role: Role.ADMIN });
    byLabel(el, T.aktionSchluessel('deploy'))!.click();
    await settle(fixture);
    const panel = el.querySelector('[data-testid="authorized-keys"]')!;
    expect(panel.textContent).toContain(T.schluessel.titel('deploy'));
    expect(calls).toContainEqual({ keys: 'deploy' });
    expect(panel.querySelector('[data-testid="keys-sync"]')?.textContent).toContain(
      T.schluessel.abweichung,
    );
    const managed = [...panel.querySelectorAll('[data-testid="managed-key-name"]')].map((n) =>
      n.textContent?.trim(),
    );
    expect(managed).toEqual(['ada-laptop', 'ops']);
    expect(panel.textContent).toContain(T.schluessel.ueberCluster('prod'));
    expect(panel.textContent).toContain(T.schluessel.status.ausstehend);
    const foreign = panel.querySelectorAll('[data-testid="foreign-key-row"]');
    expect(foreign).toHaveLength(1);
    expect(foreign[0].textContent).toContain('SHA256:foreign');
    expect(foreign[0].querySelector('button')).toBeNull();
    // Only the server-level key can be removed here.
    expect(byLabel(panel as HTMLElement, T.schluessel.entfernen('ada-laptop'))).not.toBeNull();
    expect(byLabel(panel as HTMLElement, T.schluessel.entfernen('ops'))).toBeNull();

    const select = panel.querySelector<HTMLSelectElement>('#add-key')!;
    expect([...select.options].map((o) => o.value)).toEqual(['', 'key-3']);
    select.value = 'key-3';
    select.dispatchEvent(new Event('change'));
    await settle(fixture);
    panel.querySelector<HTMLButtonElement>('[data-testid="add-key"]')!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ setKeys: 'deploy', keyIds: ['key-1', 'key-3'], inline: [] });
    expect(toast.success).toHaveBeenCalledWith(T.schluessel.gespeichert);
  });

  it('removes a server-level key after confirmation and warns when not applied', async () => {
    const { fixture, el, calls, toast } = await setup({ role: Role.ADMIN, applied: false });
    byLabel(el, T.aktionSchluessel('deploy'))!.click();
    await settle(fixture);
    byLabel(el, T.schluessel.entfernen('ada-laptop'))!.click();
    await settle(fixture);
    expect(calls).toContainEqual({ setKeys: 'deploy', keyIds: [], inline: [] });
    expect(toast.warning).toHaveBeenCalledWith(T.schluessel.gespeichertOffline);
  });

  it('is read-only for the readonly and operator roles', async () => {
    for (const role of [Role.READONLY, Role.OPERATOR]) {
      const { fixture, el } = await setup({ role });
      byLabel(el, T.aktionSchluessel('deploy'))!.click();
      await settle(fixture);
      const panel = el.querySelector('[data-testid="authorized-keys"]')!;
      expect(panel.querySelector('#add-key')).toBeNull();
      expect(panel.querySelector('[data-testid="keys-resync"]')).toBeNull();
      expect(byLabel(panel as HTMLElement, T.schluessel.entfernen('ada-laptop'))).toBeNull();
      TestBed.resetTestingModule();
    }
  });

  it('asks for a fresh second factor on SetAuthorizedKeys and retries once', async () => {
    const { fixture, el, calls, dialog, toast } = await setup({
      role: Role.ADMIN,
      setKeysErrors: [FRESH],
      totp: true,
    });
    byLabel(el, T.aktionSchluessel('deploy'))!.click();
    await settle(fixture);
    const select = el.querySelector<HTMLSelectElement>('#add-key')!;
    select.value = 'key-3';
    select.dispatchEvent(new Event('change'));
    await settle(fixture);
    el.querySelector<HTMLButtonElement>('[data-testid="add-key"]')!.click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(TotpDialog);
    expect(calls.filter((c) => 'setKeys' in c)).toHaveLength(2);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalledWith(T.schluessel.gespeichert);
  });

  it('suppresses error toast and keeps selection when Step-Up is canceled on SetAuthorizedKeys', async () => {
    const { fixture, el, calls, dialog, toast } = await setup({
      role: Role.ADMIN,
      setKeysErrors: [FRESH],
      totp: false,
    });
    byLabel(el, T.aktionSchluessel('deploy'))!.click();
    await settle(fixture);
    const select = el.querySelector<HTMLSelectElement>('#add-key')!;
    select.value = 'key-3';
    select.dispatchEvent(new Event('change'));
    await settle(fixture);
    el.querySelector<HTMLButtonElement>('[data-testid="add-key"]')!.click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(TotpDialog);
    expect(calls.filter((c) => 'setKeys' in c)).toHaveLength(1);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();
    expect(el.querySelector<HTMLSelectElement>('#add-key')!.value).toBe('key-3');
  });

  it('closes authorized keys panel and ignores stale dialogs when serverId changes', async () => {
    const { fixture, el, calls, dialog } = await setup({ role: Role.ADMIN });
    byLabel(el, T.aktionSchluessel('deploy'))!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="authorized-keys"]')).not.toBeNull();

    const closeDelete = new Subject<DeleteUserChoice | undefined>();
    dialog.open.mockImplementation((component: unknown) => {
      if (component === DeleteUserDialog) {
        return { closed: closeDelete.asObservable() };
      }
      return { closed: of(undefined) };
    });

    const removePromise = fixture.componentInstance.remove(
      (fixture.componentInstance as unknown as { rows: () => never[] }).rows()[0],
    );
    fixture.componentRef.setInput('serverId', 'srv-2');
    await settle(fixture);
    expect(el.querySelector('[data-testid="authorized-keys"]')).toBeNull();

    closeDelete.next({ confirmName: 'ada', removeHome: false });
    closeDelete.complete();
    await removePromise;
    await settle(fixture);
    expect(calls.some((c) => 'delete' in c)).toBe(false);
  });
});

describe('AccountsTab edge cases', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('shows empty state when no users exist and resets an unmatched debounced search', async () => {
    const empty = await setup({ users: [] });
    expect(empty.el.textContent).toContain(T.leerTitel);

    TestBed.resetTestingModule();
    const { fixture, el } = await setup();
    const search = el.querySelector<HTMLInputElement>('#users-search')!;
    search.value = 'nobody';
    search.dispatchEvent(new Event('input'));
    await new Promise((r) => setTimeout(r, 250));
    await settle(fixture);
    expect(userNames(el)).toEqual([]);
    expect(el.textContent).toContain(T.keinTrefferTitel);

    [...el.querySelectorAll<HTMLButtonElement>('button')]
      .find((b) => b.textContent?.trim() === T.sucheZuruecksetzen)!
      .click();
    await settle(fixture);
    expect(userNames(el)).toEqual(['ada', 'deploy']);
  });

  it('shows validation error when search exceeds searchMaxLength and keeps all rows visible', async () => {
    const { fixture, el } = await setup();
    const search = el.querySelector<HTMLInputElement>('#users-search')!;
    search.value = 'x'.repeat(DEFAULT_ACCOUNTS_SETTINGS.searchMaxLength + 1);
    search.dispatchEvent(new Event('input'));
    search.dispatchEvent(new Event('blur'));
    await new Promise((r) => setTimeout(r, 250));
    await settle(fixture);
    expect(el.textContent).toContain(T.sucheZuLang(DEFAULT_ACCOUNTS_SETTINGS.searchMaxLength));
    expect(userNames(el)).toEqual(['ada', 'deploy']);
  });

  it('passes undefined groups and serverId fallback to UserDialog when groups/server fail', async () => {
    const { fixture, el, calls } = await setup({
      groupsError: new ConnectError('no groups', Code.Unavailable),
      serverError: new ConnectError('no server', Code.Unavailable),
      userResult: undefined,
    });
    el.querySelector<HTMLButtonElement>('[data-testid="action-create-user"]')!.click();
    await settle(fixture);
    const opened = calls.find((c) => c['dialog'] === UserDialog) as {
      data: { groups: unknown; serverName: string };
    };
    expect(opened.data.groups).toBeUndefined();
    expect(opened.data.serverName).toBe('srv-1');
    expect(calls.some((c) => 'create' in c)).toBe(false);
  });

  it('reloads after modify succeeds even when setSudo fails, and skips setSudo when modify fails', async () => {
    const sudoFail = await setup({
      sudoErrors: [new ConnectError('denied', Code.PermissionDenied)],
      userResult: {
        kind: 'edit',
        modify: { name: 'deploy', locked: true, addGroups: [], removeGroups: [] },
        sudo: SudoMode.NOPASSWD,
      },
    });
    const listBefore = sudoFail.calls.filter((c) => 'list' in c).length;
    byLabel(sudoFail.el, T.aktionBearbeiten('deploy'))!.click();
    await settle(sudoFail.fixture);
    expect(sudoFail.toast.error).toHaveBeenCalledWith(T.fehler.keineBerechtigung, {
      title: T.sudoFehler,
    });
    expect(sudoFail.calls.filter((c) => 'list' in c).length).toBeGreaterThan(listBefore);

    TestBed.resetTestingModule();
    const modifyFail = await setup({
      modifyErrors: [FRESH],
      totp: false,
      userResult: {
        kind: 'edit',
        modify: { name: 'deploy', locked: true, addGroups: [], removeGroups: [] },
        sudo: SudoMode.NOPASSWD,
      },
    });
    byLabel(modifyFail.el, T.aktionBearbeiten('deploy'))!.click();
    await settle(modifyFail.fixture);
    expect(modifyFail.calls.some((c) => 'sudo' in c)).toBe(false);
    // Current behavior: AccountsTab surfaces StepUpCanceledError as an error toast (unlike AuthorizedKeysPanel).
    expect(modifyFail.toast.error).toHaveBeenCalledWith(T.fehler.zweiterFaktor, {
      title: T.speichernFehler,
    });
  });

  it('retries Step-Up on delete, closes open keys panel for the deleted user, and toggles keys panel', async () => {
    const { fixture, el, calls, dialog, toast } = await setup({
      deleteErrors: [FRESH],
      totp: true,
      deleteChoice: { confirmName: 'deploy', removeHome: false },
    });
    byLabel(el, T.aktionSchluessel('deploy'))!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="authorized-keys"]')).not.toBeNull();
    // Clicking the same user toggles it closed; clicking again reopens.
    byLabel(el, T.aktionSchluessel('deploy'))!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="authorized-keys"]')).toBeNull();
    byLabel(el, T.aktionSchluessel('deploy'))!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="authorized-keys"]')).not.toBeNull();

    byLabel(el, T.aktionLoeschen('deploy'))!.click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(TotpDialog);
    expect(calls.filter((c) => 'delete' in c)).toHaveLength(2);
    expect(el.querySelector('[data-testid="authorized-keys"]')).toBeNull();
    expect(toast.success).toHaveBeenCalledWith(T.geloescht('deploy'));
  });

  it('refreshes periodically while visible and stops the timer on destroy', async () => {
    vi.useFakeTimers();
    const { fixture, el, calls } = await setup({ tabRefreshMs: 5000, skipSettle: true });
    const flush = async () => {
      for (let i = 0; i < 10; i++) {
        await Promise.resolve();
        fixture.detectChanges();
      }
    };
    await vi.advanceTimersByTimeAsync(0);
    await flush();
    expect(userNames(el)).toEqual(['ada', 'deploy']);
    const initial = calls.filter((c) => 'list' in c).length;

    await vi.advanceTimersByTimeAsync(5000);
    await flush();
    const afterTick = calls.filter((c) => 'list' in c).length;
    expect(afterTick).toBeGreaterThan(initial);

    fixture.destroy();
    await vi.advanceTimersByTimeAsync(15000);
    expect(calls.filter((c) => 'list' in c).length).toBe(afterTick);
  });
});
