import { DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { APITokenService, type APIToken } from '../../../gen/zenitdeck/api/v1/tokens_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testUser } from '../../testing/fixtures';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { API_TOKENS_SETTINGS, DEFAULT_API_TOKENS_SETTINGS } from './api-tokens-settings';
import { ApiTokensPage } from './api-tokens-page';
import { CreateTokenDialog } from './create-token-dialog';
import { testToken } from './testing';

const T = TEXTE.apiTokens;
const FRESH_MFA = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);

interface Options {
  role?: Role;
  confirm?: boolean | undefined;
  created?: boolean;
  tokens?: APIToken[];
  listErrors?: ConnectError[];
  revokeError?: ConnectError;
  refreshMs?: number;
  listDeferred?: Promise<APIToken[]>;
  skipSettle?: boolean;
}

async function setupPage(options: Options = {}) {
  const calls: Record<string, unknown>[] = [];
  const listErrors = [...(options.listErrors ?? [])];
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(options.confirm === undefined && 'confirm' in options ? undefined : (options.confirm ?? true))),
    open: vi.fn(() => ({ closed: of(options.created) })),
  };
  const transport = createRouterTransport((router) =>
    router.service(APITokenService, {
      listTokens: async (req) => {
        calls.push({ list: { allUsers: req.allUsers, includeEnded: req.includeEnded } });
        if (options.listDeferred) {
          return { tokens: await options.listDeferred };
        }
        const err = listErrors.shift();
        if (err) {
          throw err;
        }
        return {
          tokens: options.tokens ?? [
            testToken({ id: 't1', name: 'laptop' }),
            testToken({ id: 't2', name: 'ci', dangerous: true, username: 'bob' }),
          ],
        };
      },
      revokeToken: (req) => {
        calls.push({ revoke: req.id });
        if (options.revokeError) {
          throw options.revokeError;
        }
        return { token: testToken({ id: req.id }) };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: API_TOKENS_SETTINGS,
        useValue: { ...DEFAULT_API_TOKENS_SETTINGS, refreshMs: options.refreshMs ?? 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(options.role ?? Role.OPERATOR));
  const fixture = TestBed.createComponent(ApiTokensPage);
  if (!options.skipSettle) {
    await settle(fixture);
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, dialog, toast };
}

describe('ApiTokensPage', () => {
  it('lists the own tokens with the dangerous badge', async () => {
    const { el, calls } = await setupPage();
    expect(calls[0]).toEqual({ list: { allUsers: false, includeEnded: false } });
    expect(el.querySelectorAll('[data-testid="api-token-row"]')).toHaveLength(2);
    expect(el.querySelectorAll('[data-testid="api-token-dangerous-badge"]')).toHaveLength(1);
    // Only admins can switch to all users.
    expect(el.textContent).not.toContain(T.alleBenutzer);
  });

  it.each([
    { role: Role.ADMIN, toggle: true },
    { role: Role.READONLY, toggle: false },
  ])('shows the all-users toggle for role $role: $toggle', async ({ role, toggle }) => {
    const { el } = await setupPage({ role });
    expect(el.textContent?.includes(T.alleBenutzer)).toBe(toggle);
  });

  it('opens the create dialog and reloads after a creation', async () => {
    const { fixture, el, calls, dialog } = await setupPage({ created: true });
    buttonByText(el, T.anlegen).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(CreateTokenDialog);
    expect(calls.filter((c) => 'list' in c)).toHaveLength(2);
  });

  it.each([
    { name: 'confirmed', confirm: true, revoked: ['t1'] },
    { name: 'canceled', confirm: false, revoked: [] },
  ])('revokes only after the confirmation ($name)', async ({ confirm, revoked }) => {
    const { fixture, el, calls, dialog, toast } = await setupPage({ confirm });
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.widerrufenAktion('laptop')}"]`)!.click();
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ title: T.widerrufen.titel('laptop'), danger: true }),
    );
    expect(calls.filter((c) => 'revoke' in c).map((c) => c['revoke'])).toEqual(revoked);
    expect(toast.success).toHaveBeenCalledTimes(revoked.length);
  });

  it('reports a failed revoke and clears busy state', async () => {
    const { fixture, el, calls, toast } = await setupPage({
      revokeError: new ConnectError('api token already revoked', Code.FailedPrecondition),
    });
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.widerrufenAktion('laptop')}"]`)!.click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('already revoked'), {
      title: T.widerrufen.fehler,
    });
    expect(toast.success).not.toHaveBeenCalled();
    expect(calls.filter((c) => 'list' in c)).toHaveLength(1);
    expect(
      (fixture.componentInstance as unknown as { busy(): string | undefined }).busy(),
    ).toBeUndefined();
  });

  it('treats an undefined confirm dialog result as canceled', async () => {
    const { fixture, el, calls, toast } = await setupPage({ confirm: undefined });
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.widerrufenAktion('laptop')}"]`)!.click();
    await settle(fixture);
    expect(calls.some((c) => 'revoke' in c)).toBe(false);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('does not reload when the create dialog is canceled', async () => {
    const { fixture, el, calls } = await setupPage({ created: false });
    buttonByText(el, T.anlegen).click();
    await settle(fixture);
    expect(calls.filter((c) => 'list' in c)).toHaveLength(1);
  });

  it('lets admins toggle allUsers to show the username column and hides it for others', async () => {
    const { fixture, el, calls } = await setupPage({ role: Role.ADMIN });
    const headers = () => [...el.querySelectorAll('th')].map((th) => th.textContent?.trim());
    expect(headers()).not.toContain(T.spalten.benutzer);
    const toggles = el.querySelectorAll<HTMLInputElement>('z-toggle input');
    toggles[0].click();
    await settle(fixture);
    expect(calls.at(-1)).toEqual({ list: { allUsers: true, includeEnded: false } });
    expect(headers()).toContain(T.spalten.benutzer);
    expect(el.textContent).toContain('bob');

    toggles[0].click();
    await settle(fixture);
    expect(calls.at(-1)).toEqual({ list: { allUsers: false, includeEnded: false } });
    expect(headers()).not.toContain(T.spalten.benutzer);
  });

  it.each([Role.OPERATOR, Role.READONLY, Role.UNSPECIFIED])(
    'enforces allUsers=false for non-admin role %s even if toggled programmatically',
    async (role) => {
      const { fixture, el, calls } = await setupPage({ role });
      const headers = () => [...el.querySelectorAll('th')].map((th) => th.textContent?.trim());
      expect(el.textContent).not.toContain(T.alleBenutzer);
      expect(headers()).not.toContain(T.spalten.benutzer);
      (fixture.componentInstance as unknown as { allUsers: { set(v: boolean): void } }).allUsers.set(
        true,
      );
      await settle(fixture);
      expect(
        calls.filter((c) => 'list' in c).every((c) => (c['list'] as { allUsers: boolean }).allUsers === false),
      ).toBe(true);
      expect(headers()).not.toContain(T.spalten.benutzer);
      expect(el.textContent).not.toContain('bob');
      for (const row of el.querySelectorAll('[data-testid="api-token-row"]')) {
        expect(row.querySelectorAll('td')).toHaveLength(headers().length);
      }
    },
  );

  it('toggles includeEnded and hides revoke action for expired and revoked tokens', async () => {
    const now = new Date();
    const tokens = [
      testToken({ id: 'act', name: 'active-tok' }, now),
      testToken(
        {
          id: 'soon',
          name: 'soon-tok',
          expiresAt: timestampFromDate(new Date(now.getTime() + 2 * 86_400_000)),
        },
        now,
      ),
      testToken(
        {
          id: 'exp',
          name: 'expired-tok',
          expiresAt: timestampFromDate(new Date(now.getTime() - 86_400_000)),
        },
        now,
      ),
      testToken(
        {
          id: 'rev',
          name: 'revoked-tok',
          revokedAt: timestampFromDate(new Date(now.getTime() - 3_600_000)),
          revokedBy: 'root',
        },
        now,
      ),
    ];
    const { fixture, el, calls } = await setupPage({ tokens });
    const endedToggle = el.querySelector<HTMLInputElement>('z-toggle input')!;
    endedToggle.click();
    await settle(fixture);
    expect(calls.at(-1)).toEqual({ list: { allUsers: false, includeEnded: true } });
    expect(el.querySelector(`[aria-label="${T.widerrufenAktion('active-tok')}"]`)).not.toBeNull();
    expect(el.querySelector(`[aria-label="${T.widerrufenAktion('soon-tok')}"]`)).not.toBeNull();
    expect(el.querySelector(`[aria-label="${T.widerrufenAktion('expired-tok')}"]`)).toBeNull();
    expect(el.querySelector(`[aria-label="${T.widerrufenAktion('revoked-tok')}"]`)).toBeNull();
    expect(el.textContent).toContain(T.zustand.widerrufenVon('root'));
  });

  it('shows the empty state and opens create dialog from it', async () => {
    const { fixture, el, calls, dialog } = await setupPage({ tokens: [], created: true });
    expect(el.textContent).toContain(T.leerTitel);
    expect(el.querySelectorAll('[data-testid="api-token-row"]')).toHaveLength(0);
    buttonByText(el, T.leerAnlegen).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(CreateTokenDialog);
    expect(calls.filter((c) => 'list' in c)).toHaveLength(2);
  });

  it('shows load error alert and recovers on retry', async () => {
    const { fixture, el, calls } = await setupPage({
      listErrors: [new ConnectError('panel unavailable', Code.Unavailable)],
    });
    const alert = el.querySelector('z-alert[status="danger"]');
    expect(alert?.textContent).toContain(T.ladeFehlerTitel);
    expect(alert?.textContent).toContain('panel unavailable');
    buttonByText(el, T.erneutLaden).click();
    await settle(fixture);
    expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
    expect(el.querySelectorAll('[data-testid="api-token-row"]')).toHaveLength(2);
    expect(calls.filter((c) => 'list' in c)).toHaveLength(2);
  });

  it('shows skeleton while initial list is loading and reloads via refresh button', async () => {
    let resolveList!: (tokens: APIToken[]) => void;
    const listDeferred = new Promise<APIToken[]>((resolve) => {
      resolveList = resolve;
    });
    const { fixture, el, calls } = await setupPage({ listDeferred, skipSettle: true });
    fixture.detectChanges();
    await new Promise((r) => setTimeout(r, 10));
    fixture.detectChanges();
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);

    // Clicking refresh while loading must not queue a duplicate call.
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.neuLaden}"]`)!.click();
    await new Promise((r) => setTimeout(r, 10));
    expect(calls.filter((c) => 'list' in c)).toHaveLength(1);

    resolveList([testToken({ id: 't1', name: 'laptop' })]);
    await settle(fixture);
    expect(el.querySelectorAll('z-skeleton')).toHaveLength(0);
    expect(el.querySelectorAll('[data-testid="api-token-row"]')).toHaveLength(1);

    // Refresh button reloads once idle.
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.neuLaden}"]`)!.click();
    await settle(fixture);
    expect(calls.filter((c) => 'list' in c)).toHaveLength(2);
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
      const { fixture, calls } = await setupPage({ refreshMs: 60_000, skipSettle: true });
      fixture.detectChanges();
      await vi.advanceTimersByTimeAsync(10);
      const listCount = () => calls.filter((c) => 'list' in c).length;
      expect(listCount()).toBe(1);

      await vi.advanceTimersByTimeAsync(60_000);
      expect(listCount()).toBe(2);

      // Hide tab: polling pauses.
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(180_000);
      expect(listCount()).toBe(2);

      // Become visible again: immediate catch-up reload + resumed interval.
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(10);
      expect(listCount()).toBe(3);

      await vi.advanceTimersByTimeAsync(60_000);
      expect(listCount()).toBe(4);

      // Destroy stops timer and visibility listener.
      fixture.destroy();
      await vi.advanceTimersByTimeAsync(120_000);
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(10);
      expect(listCount()).toBe(4);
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

describe('CreateTokenDialog', () => {
  interface DialogOptions {
    role?: Role;
    stepUpRun?: (fn: () => Promise<unknown>) => Promise<unknown>;
    useRealStepUp?: boolean;
    stepUpResult?: boolean | undefined;
    failFirstCreate?: ConnectError;
  }

  async function setupDialog(options: DialogOptions = {}) {
    const requests: Record<string, unknown>[] = [];
    let attempt = 0;
    const transport = createRouterTransport((router) =>
      router.service(APITokenService, {
        createToken: (req) => {
          attempt++;
          requests.push({ name: req.name, role: req.role, dangerous: req.dangerous });
          if (attempt === 1 && options.failFirstCreate) {
            throw options.failFirstCreate;
          }
          return {
            token: testToken({ name: req.name, role: req.role, dangerous: req.dangerous }),
            secret: 'zdp_secretvalue',
          };
        },
      }),
    );
    const ref = { close: vi.fn() };
    const toast = { success: vi.fn(), error: vi.fn() };
    const dialog = { open: vi.fn(() => ({ closed: of(options.stepUpResult) })) };
    const stepUpMock = {
      run: vi.fn(options.stepUpRun ?? ((fn: () => Promise<unknown>) => fn())),
    };
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: DialogRef, useValue: ref },
        { provide: ZDialog, useValue: dialog },
        { provide: ZToast, useValue: toast },
        ...(options.useRealStepUp ? [] : [{ provide: StepUp, useValue: stepUpMock }]),
      ],
    });
    TestBed.inject(SessionStore).set(testUser(options.role ?? Role.OPERATOR));
    const fixture = TestBed.createComponent(CreateTokenDialog);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const submit = async () => {
      el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
      await settle(fixture, 8);
    };
    return { fixture, el, ref, toast, dialog, stepUp: stepUpMock, requests, submit };
  }

  it('offers only roles up to the own one', async () => {
    const { el } = await setupDialog();
    const options = [...el.querySelectorAll<HTMLOptionElement>('#api-token-role option')];
    expect(options.map((o) => o.textContent?.trim())).toEqual([
      TEXTE.rollen.lesen,
      TEXTE.rollen.operator,
    ]);
  });

  it('rejects an empty name without a request', async () => {
    const { el, requests, submit } = await setupDialog();
    await submit();
    expect(el.textContent).toContain(T.validierung.nameFehlt);
    expect(requests).toHaveLength(0);
  });

  it('creates a dangerous token through StepUp and shows the secret once', async () => {
    const { fixture, el, ref, stepUp, requests, submit } = await setupDialog();
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'deploy');
    const dangerous = el.querySelector<HTMLInputElement>(
      '[data-testid="api-token-dangerous"] input',
    )!;
    dangerous.click();
    await settle(fixture);
    const ttl = [...el.querySelectorAll<HTMLOptionElement>('#api-token-ttl option')];
    expect(ttl.map((o) => Number(o.value))).toEqual(DEFAULT_API_TOKENS_SETTINGS.dangerousTtlHours);
    await submit();
    expect(stepUp.run).toHaveBeenCalled();
    expect(requests).toEqual([{ name: 'deploy', role: Role.OPERATOR, dangerous: true }]);
    const secret = el.querySelector<HTMLTextAreaElement>('[data-testid="token-secret"] textarea');
    expect(secret?.value).toBe('zdp_secretvalue');
    buttonByText(el, T.dialog.fertig).click();
    expect(ref.close).toHaveBeenCalledWith(true);
  });

  it('stays on the form without error alert or toast when the second factor is canceled', async () => {
    const { el, ref, toast, requests, submit } = await setupDialog({
      stepUpRun: () => Promise.reject(new StepUpCanceledError()),
    });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'deploy');
    await submit();
    expect(requests).toHaveLength(0);
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
    expect(el.querySelector('[data-testid="token-secret"]')).toBeNull();
    expect(el.querySelector('form')).not.toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it.each([
    { name: 'admin token', userRole: Role.ADMIN, wantRole: Role.ADMIN, dangerous: false },
    { name: 'unspecified role token', userRole: Role.UNSPECIFIED, wantRole: Role.UNSPECIFIED, dangerous: false },
    { name: 'dangerous operator token', userRole: Role.OPERATOR, wantRole: Role.OPERATOR, dangerous: true },
  ])('retries $name after Step-Up MFA succeeds', async ({ userRole, wantRole, dangerous }) => {
    const { fixture, el, dialog, toast, requests, submit } = await setupDialog({
      role: userRole,
      useRealStepUp: true,
      stepUpResult: true,
      failFirstCreate: FRESH_MFA,
    });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'admin-cli');
    if (dangerous) {
      el.querySelector<HTMLInputElement>('[data-testid="api-token-dangerous"] input')!.click();
      await settle(fixture);
    }
    await submit();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(requests).toEqual([
      { name: 'admin-cli', role: wantRole, dangerous },
      { name: 'admin-cli', role: wantRole, dangerous },
    ]);
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="token-secret"]')).not.toBeNull();
  });

  it('suppresses error alert and toast when Step-Up is canceled for an admin token', async () => {
    const { el, ref, dialog, toast, requests, submit } = await setupDialog({
      role: Role.ADMIN,
      useRealStepUp: true,
      stepUpResult: false,
      failFirstCreate: FRESH_MFA,
    });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'admin-cli');
    await submit();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(requests).toHaveLength(1);
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
    expect(el.querySelector('[data-testid="token-secret"]')).toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });
});
