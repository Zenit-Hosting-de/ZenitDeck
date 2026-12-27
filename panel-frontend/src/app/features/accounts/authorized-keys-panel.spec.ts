import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of, Subject } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  AccountService,
  KeySource,
  SSHKeyLibraryService,
  type ListAuthorizedKeysResponse,
} from '../../../gen/zenitdeck/api/v1/accounts_pb';
import {
  LogicalClusterSchema,
  LogicalClusterService,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { formatDateTime } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testKey } from '../ssh-keys/testing';
import { AuthorizedKeysPanel } from './authorized-keys-panel';
import { testAuthorizedKey, testDesired, testKeysResponse } from './testing';

const K = TEXTE.accounts.schluessel;
const FRESH = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);

const SERVER_KEY = testAuthorizedKey({
  fingerprint: 'SHA256:srv',
  keyId: 'key-1',
  keyName: 'ada-laptop',
  comment: 'ada@workstation',
});
const CLUSTER_KEY = testAuthorizedKey({
  fingerprint: 'SHA256:cl',
  keyId: 'key-2',
  keyName: 'ops-team',
  comment: 'ops-team',
});
const INLINE_KEY = testAuthorizedKey({
  fingerprint: 'SHA256:in',
  keyId: '',
  keyName: '',
  comment: 'ci@runner',
  publicKey: 'ssh-ed25519 BBBB ci@runner',
});

interface SetupOptions {
  serverId?: string;
  user?: string;
  canEdit?: boolean;
  response?: ListAuthorizedKeysResponse | (() => Promise<ListAuthorizedKeysResponse> | ListAuthorizedKeysResponse);
  listError?: ConnectError;
  libraryError?: ConnectError;
  clustersError?: ConnectError;
  libraryKeys?: ReturnType<typeof testKey>[];
  setKeysErrors?: ConnectError[];
  setKeysResponse?: { applied: boolean; error: string } | (() => Promise<{ applied: boolean; error: string }>);
  confirm?: boolean | (() => Subject<boolean | undefined>);
  totp?: boolean;
  skipSettle?: boolean;
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

async function setup(options: SetupOptions = {}) {
  const calls: Record<string, unknown>[] = [];
  const setKeysErrors = [...(options.setKeysErrors ?? [])];
  let listCount = 0;
  let libraryCount = 0;
  let failList = options.listError;

  const toast = { success: vi.fn(), error: vi.fn(), warning: vi.fn(), info: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => {
      if (typeof options.confirm === 'function') {
        return options.confirm().asObservable();
      }
      return of(options.confirm ?? true);
    }),
    open: vi.fn((component: unknown) => {
      calls.push({ dialog: component });
      if (component === StepUpDialog) {
        return { closed: of(options.totp ?? true) };
      }
      return { closed: of(undefined) };
    }),
  };

  const defaultResponse = testKeysResponse({
    desired: [
      testDesired(SERVER_KEY, [KeySource.SERVER]),
      testDesired(CLUSTER_KEY, [KeySource.CLUSTER], ['c1', 'unknown-c']),
      testDesired(INLINE_KEY, [KeySource.INLINE]),
    ],
    managed: [SERVER_KEY, CLUSTER_KEY],
    foreign: [
      testAuthorizedKey({ fingerprint: 'SHA256:foreign', comment: 'legacy', keyId: '', publicKey: '' }),
    ],
    inSync: false,
    lastSyncedAt: timestampFromDate(new Date('2026-12-07T10:30:00Z')),
  });

  const transport = createRouterTransport((router) => {
    router.service(AccountService, {
      listAuthorizedKeys: async (req) => {
        listCount++;
        calls.push({ list: req.serverId, user: req.user });
        if (failList) {
          throw failList;
        }
        if (typeof options.response === 'function') {
          return options.response();
        }
        return options.response ?? defaultResponse;
      },
      setAuthorizedKeys: async (req) => {
        calls.push({
          setKeys: req.serverId,
          user: req.user,
          keyIds: req.keyIds,
          inlineKeys: req.inlineKeys,
        });
        const err = setKeysErrors.shift();
        if (err) {
          throw err;
        }
        if (typeof options.setKeysResponse === 'function') {
          const res = await options.setKeysResponse();
          return { desired: [], applied: res.applied, error: res.error };
        }
        return {
          desired: [],
          applied: options.setKeysResponse?.applied ?? true,
          error: options.setKeysResponse?.error ?? '',
        };
      },
    });
    router.service(SSHKeyLibraryService, {
      listKeys: () => {
        libraryCount++;
        if (options.libraryError) {
          throw options.libraryError;
        }
        return {
          keys: options.libraryKeys ?? [
            testKey({ id: 'key-1', name: 'ada-laptop', fingerprint: 'SHA256:srv' }),
            testKey({ id: 'key-3', name: 'bob-laptop', fingerprint: 'SHA256:bob' }),
            testKey({ id: 'key-exp', name: 'expired', fingerprint: 'SHA256:exp', expired: true }),
          ],
        };
      },
    });
    router.service(LogicalClusterService, {
      listClusters: () => {
        if (options.clustersError) {
          throw options.clustersError;
        }
        return {
          clusters: [create(LogicalClusterSchema, { id: 'c1', name: 'prod' })],
        };
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
    ],
  });

  const fixture = TestBed.createComponent(AuthorizedKeysPanel);
  fixture.componentRef.setInput('serverId', options.serverId ?? 'srv-1');
  fixture.componentRef.setInput('user', options.user ?? 'deploy');
  fixture.componentRef.setInput('canEdit', options.canEdit ?? true);
  if (options.skipSettle) {
    fixture.detectChanges();
  } else {
    await settle(fixture);
  }

  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    calls,
    toast,
    dialog,
    listCount: () => listCount,
    libraryCount: () => libraryCount,
    clearListError: () => {
      failList = undefined;
    },
  };
}

const byLabel = (el: HTMLElement, label: string) =>
  el.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);

describe('AuthorizedKeysPanel', () => {
  it('shows a skeleton while keys are loading and skips duplicate reload', async () => {
    let resolveLoad!: (res: ListAuthorizedKeysResponse) => void;
    const pending = new Promise<ListAuthorizedKeysResponse>((r) => {
      resolveLoad = r;
    });
    const { fixture, el, listCount } = await setup({
      response: () => pending,
      skipSettle: true,
    });
    expect(el.querySelector('z-skeleton')).not.toBeNull();
    expect(el.querySelector('[data-testid="authorized-keys"]')?.getAttribute('aria-label')).toBe(
      K.laedt,
    );

    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(listCount()).toBe(1);
    });
    byLabel(el, K.neuLaden)!.click();
    fixture.detectChanges();
    expect(listCount()).toBe(1);

    resolveLoad(testKeysResponse({ inSync: true }));
    await settle(fixture);
    expect(el.querySelector('z-skeleton')).toBeNull();
    expect(el.querySelector('[data-testid="keys-sync"]')?.textContent).toContain(K.synchron);
  });

  it('shows load error with retry button', async () => {
    const { fixture, el, clearListError, listCount } = await setup({
      listError: new ConnectError('down', Code.Unavailable),
    });
    expect(el.textContent).toContain(K.ladeFehler);
    expect(el.textContent).toContain(TEXTE.accounts.fehler.offline);

    clearListError();
    const retry = [...el.querySelectorAll<HTMLButtonElement>('button')].find(
      (b) => b.textContent?.trim() === TEXTE.accounts.erneutLaden,
    )!;
    retry.click();
    await settle(fixture);
    expect(listCount()).toBe(2);
    expect(el.textContent).not.toContain(K.ladeFehler);
  });

  it('renders sync timestamp, never-synced fallback, empty states, and cluster names', async () => {
    const { el } = await setup();
    const locale = TestBed.inject(APP_SETTINGS).locale;
    expect(el.textContent).toContain(
      K.zuletzt(formatDateTime(new Date('2026-12-07T10:30:00Z'), locale)),
    );
    expect(el.textContent).toContain(K.ueberCluster('prod, unknown-c'));
    expect(el.textContent).toContain(' · ada@workstation');
    // Same comment as name is not repeated.
    expect(el.textContent).not.toContain(' · ops-team');

    TestBed.resetTestingModule();
    const empty = await setup({ response: testKeysResponse({ inSync: true }) });
    expect(empty.el.textContent).toContain(K.nieUebertragen);
    expect(empty.el.textContent).toContain(K.verwaltetLeer);
    expect(empty.el.textContent).toContain(K.fremdLeer);
    expect(empty.el.querySelector('[data-testid="keys-resync"]')).toBeNull();
  });

  it('falls back to raw cluster ids when clusters cannot be loaded', async () => {
    const { el } = await setup({
      clustersError: new ConnectError('no clusters', Code.Unavailable),
    });
    expect(el.textContent).toContain(K.ueberCluster('c1, unknown-c'));
  });

  it('does not fetch library keys when canEdit is false and hides edit controls', async () => {
    const { el, libraryCount } = await setup({ canEdit: false });
    expect(libraryCount()).toBe(0);
    expect(el.querySelector('#add-key')).toBeNull();
    expect(el.querySelector('[data-testid="keys-resync"]')).toBeNull();
    expect(byLabel(el, K.entfernen('ada-laptop'))).toBeNull();
    expect(byLabel(el, K.entfernen('ci@runner'))).toBeNull();
  });

  it('shows library warning and empty addable state', async () => {
    const { el } = await setup({
      canEdit: true,
      libraryError: new ConnectError('boom', Code.Unavailable),
    });
    expect(el.textContent).toContain(K.bibliothekFehler);

    TestBed.resetTestingModule();
    const emptyLib = await setup({
      canEdit: true,
      libraryKeys: [testKey({ id: 'key-1', name: 'ada-laptop', fingerprint: 'SHA256:srv' })],
    });
    expect(emptyLib.el.textContent).toContain(K.bibliothekLeer);
  });

  it('adds a key, emits changed, clears selection, and ignores empty add', async () => {
    const { fixture, el, calls, toast } = await setup({ canEdit: true });
    const changed = vi.fn();
    fixture.componentInstance.changed.subscribe(changed);

    await fixture.componentInstance.add();
    expect(calls.some((c) => 'setKeys' in c)).toBe(false);

    const select = el.querySelector<HTMLSelectElement>('#add-key')!;
    select.value = 'key-3';
    select.dispatchEvent(new Event('change'));
    await settle(fixture);
    el.querySelector<HTMLButtonElement>('[data-testid="add-key"]')!.click();
    await settle(fixture);

    expect(calls).toContainEqual({
      setKeys: 'srv-1',
      user: 'deploy',
      keyIds: ['key-1', 'key-3'],
      inlineKeys: ['ssh-ed25519 BBBB ci@runner'],
    });
    expect(toast.success).toHaveBeenCalledWith(K.gespeichert);
    expect(changed).toHaveBeenCalledTimes(1);
    expect(el.querySelector<HTMLSelectElement>('#add-key')!.value).toBe('');
  });

  it('warns with detail when saved keys are not applied offline', async () => {
    const { fixture, el, toast } = await setup({
      canEdit: true,
      setKeysResponse: { applied: false, error: 'agent disconnected' },
    });
    el.querySelector<HTMLButtonElement>('[data-testid="keys-resync"]')!.click();
    await settle(fixture);
    expect(toast.warning).toHaveBeenCalledWith(`${K.gespeichertOffline} (agent disconnected)`);
  });

  it('asks confirmation before removing a server key and respects cancel', async () => {
    const { fixture, el, calls, dialog } = await setup({ canEdit: true, confirm: false });
    byLabel(el, K.entfernen('ada-laptop'))!.click();
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ title: K.entfernenTitel('ada-laptop'), danger: true }),
    );
    expect(calls.some((c) => 'setKeys' in c)).toBe(false);
  });

  it('removes an inline key while keeping server library keys', async () => {
    const { fixture, el, calls } = await setup({ canEdit: true, confirm: true });
    byLabel(el, K.entfernen('ci@runner'))!.click();
    await settle(fixture);
    expect(calls).toContainEqual({
      setKeys: 'srv-1',
      user: 'deploy',
      keyIds: ['key-1'],
      inlineKeys: [],
    });
  });

  it('retries Step-Up once and suppresses error toast when canceled', async () => {
    const retry = await setup({ canEdit: true, setKeysErrors: [FRESH], totp: true });
    retry.el.querySelector<HTMLButtonElement>('[data-testid="keys-resync"]')!.click();
    await settle(retry.fixture);
    expect(retry.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(retry.calls.filter((c) => 'setKeys' in c)).toHaveLength(2);
    expect(retry.toast.success).toHaveBeenCalledWith(K.gespeichert);
    expect(retry.toast.error).not.toHaveBeenCalled();

    TestBed.resetTestingModule();
    const cancel = await setup({ canEdit: true, setKeysErrors: [FRESH], totp: false });
    const select = cancel.el.querySelector<HTMLSelectElement>('#add-key')!;
    select.value = 'key-3';
    select.dispatchEvent(new Event('change'));
    await settle(cancel.fixture);
    cancel.el.querySelector<HTMLButtonElement>('[data-testid="add-key"]')!.click();
    await settle(cancel.fixture);
    expect(cancel.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(cancel.calls.filter((c) => 'setKeys' in c)).toHaveLength(1);
    expect(cancel.toast.error).not.toHaveBeenCalled();
    expect(cancel.toast.success).not.toHaveBeenCalled();
    expect(cancel.el.querySelector<HTMLSelectElement>('#add-key')!.value).toBe('key-3');
  });

  it('shows an error toast on non-MFA save failures', async () => {
    const { fixture, el, toast } = await setup({
      canEdit: true,
      setKeysErrors: [new ConnectError('offline', Code.Unavailable)],
    });
    el.querySelector<HTMLButtonElement>('[data-testid="keys-resync"]')!.click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(TEXTE.accounts.fehler.offline, {
      title: K.speichernFehler,
    });
  });

  it('emits closed on close button click', async () => {
    const { fixture, el } = await setup();
    const closed = vi.fn();
    fixture.componentInstance.closed.subscribe(closed);
    byLabel(el, K.schliessen)!.click();
    expect(closed).toHaveBeenCalledTimes(1);
  });

  it('ignores stale confirm and in-flight save when serverId or user changes', async () => {
    const confirm$ = new Subject<boolean | undefined>();
    let resolveSave!: (res: { applied: boolean; error: string }) => void;
    const { fixture, el, calls, toast } = await setup({
      canEdit: true,
      confirm: () => confirm$,
      setKeysResponse: () =>
        new Promise((r) => {
          resolveSave = r;
        }),
    });

    // 1. User changes while delete confirmation is open.
    byLabel(el, K.entfernen('ada-laptop'))!.click();
    await settle(fixture);
    fixture.componentRef.setInput('user', 'ada');
    await settle(fixture);
    confirm$.next(true);
    confirm$.complete();
    await settle(fixture);
    expect(calls.some((c) => 'setKeys' in c)).toBe(false);

    // 2. Server changes while resync save is in flight.
    const changed = vi.fn();
    fixture.componentInstance.changed.subscribe(changed);
    const savePromise = fixture.componentInstance.resync();
    fixture.componentRef.setInput('serverId', 'srv-2');
    await settle(fixture);
    resolveSave({ applied: true, error: '' });
    await savePromise;
    await settle(fixture);
    expect(toast.success).not.toHaveBeenCalled();
    expect(changed).not.toHaveBeenCalled();
  });
});
