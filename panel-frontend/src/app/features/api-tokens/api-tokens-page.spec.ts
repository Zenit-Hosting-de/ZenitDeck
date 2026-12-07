import { DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { APITokenService } from '../../../gen/zenitdeck/api/v1/tokens_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { testUser } from '../../testing/fixtures';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { API_TOKENS_SETTINGS, DEFAULT_API_TOKENS_SETTINGS } from './api-tokens-settings';
import { ApiTokensPage } from './api-tokens-page';
import { CreateTokenDialog } from './create-token-dialog';
import { testToken } from './testing';

const T = TEXTE.apiTokens;

interface Options {
  role?: Role;
  confirm?: boolean;
  created?: boolean;
  revokeError?: ConnectError;
}

async function setupPage(options: Options = {}) {
  const calls: Record<string, unknown>[] = [];
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(options.confirm ?? true)),
    open: vi.fn(() => ({ closed: of(options.created) })),
  };
  const transport = createRouterTransport((router) =>
    router.service(APITokenService, {
      listTokens: (req) => {
        calls.push({ list: { allUsers: req.allUsers, includeEnded: req.includeEnded } });
        return {
          tokens: [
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
      { provide: API_TOKENS_SETTINGS, useValue: { ...DEFAULT_API_TOKENS_SETTINGS, refreshMs: 0 } },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(options.role ?? Role.OPERATOR));
  const fixture = TestBed.createComponent(ApiTokensPage);
  await settle(fixture);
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

  it('reports a failed revoke', async () => {
    const { fixture, el, toast } = await setupPage({
      revokeError: new ConnectError('api token already revoked', Code.FailedPrecondition),
    });
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.widerrufenAktion('laptop')}"]`)!.click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('already revoked'), {
      title: T.widerrufen.fehler,
    });
  });
});

describe('CreateTokenDialog', () => {
  async function setupDialog(stepUpRun?: (fn: () => Promise<unknown>) => Promise<unknown>) {
    const requests: Record<string, unknown>[] = [];
    const transport = createRouterTransport((router) =>
      router.service(APITokenService, {
        createToken: (req) => {
          requests.push({ name: req.name, role: req.role, dangerous: req.dangerous });
          return {
            token: testToken({ name: req.name, dangerous: req.dangerous }),
            secret: 'zdp_secretvalue',
          };
        },
      }),
    );
    const ref = { close: vi.fn() };
    const stepUp = { run: vi.fn(stepUpRun ?? ((fn: () => Promise<unknown>) => fn())) };
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: DialogRef, useValue: ref },
        { provide: StepUp, useValue: stepUp },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
      ],
    });
    TestBed.inject(SessionStore).set(testUser(Role.OPERATOR));
    const fixture = TestBed.createComponent(CreateTokenDialog);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const submit = async () => {
      el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
      await settle(fixture, 8);
    };
    return { fixture, el, ref, stepUp, requests, submit };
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

  it('stays on the form when the second factor is canceled', async () => {
    const { el, ref, requests, submit } = await setupDialog(() =>
      Promise.reject(new StepUpCanceledError()),
    );
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'deploy');
    await submit();
    expect(requests).toHaveLength(0);
    expect(el.querySelector('[data-testid="token-secret"]')).toBeNull();
    expect(el.querySelector('form')).not.toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });
});
