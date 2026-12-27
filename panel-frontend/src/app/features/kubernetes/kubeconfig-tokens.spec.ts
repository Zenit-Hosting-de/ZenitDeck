import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  KubernetesService,
  type ListKubeconfigTokensRequest,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { KubeconfigTokens } from './kubeconfig-tokens';
import { testToken, ts } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes.tokens;
const future = () => ({ seconds: BigInt(Math.floor(Date.now() / 1000) + 3600), nanos: 0 });

interface SetupOpts {
  empty?: boolean;
  failList?: boolean;
  failRevoke?: boolean;
  endedToken?: boolean;
}

async function setup(role: Role, clusterId = '', opts: SetupOpts = {}) {
  const lists: ListKubeconfigTokensRequest[] = [];
  const revoked: string[] = [];
  let failList = opts.failList ?? false;
  const transport = createRouterTransport((router) =>
    router.service(KubernetesService, {
      listKubeconfigTokens: (req) => {
        lists.push(req);
        if (failList) {
          throw new ConnectError('down', Code.Unavailable);
        }
        if (opts.empty) {
          return { tokens: [] };
        }
        const tokens = [
          testToken({ expiresAt: future() }),
          testToken({ id: 't2', name: 'CI', username: 'bob', expiresAt: future() }),
        ];
        if (opts.endedToken) {
          tokens.push(
            testToken({
              id: 't3',
              name: 'Old',
              revokedAt: ts('2026-12-01T00:00:00Z'),
              expiresAt: future(),
            }),
          );
        }
        return { tokens: tokens.filter((t) => !revoked.includes(t.id)) };
      },
      revokeKubeconfigToken: (req) => {
        if (opts.failRevoke) {
          throw new ConnectError('denied', Code.PermissionDenied);
        }
        revoked.push(req.id);
        return {};
      },
    }),
  );
  const dialog = { confirm: vi.fn(() => of(true)) };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const fixture = TestBed.createComponent(KubeconfigTokens);
  fixture.componentRef.setInput('clusterId', clusterId);
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  return {
    fixture,
    el,
    lists,
    revoked,
    dialog,
    toast,
    recoverList: () => (failList = false),
  };
}

const rows = (el: HTMLElement) =>
  [...el.querySelectorAll('[data-testid="token-row"]')].map((r) =>
    r.textContent?.replace(/\s+/g, ' ').trim(),
  );

describe('KubeconfigTokens', () => {
  it('lists the own tokens with cluster column', async () => {
    const { el, lists } = await setup(Role.READONLY);
    expect(lists.at(-1)).toMatchObject({ allUsers: false, clusterId: '', includeEnded: false });
    expect(rows(el)[0]).toContain('Laptop');
    expect(rows(el)[0]).toContain('prod');
    expect(rows(el)[0]).toContain(T.zustand.aktiv);
    // Only admins can switch to all users.
    expect(el.textContent).not.toContain(T.alleBenutzer);
  });

  it('filters by cluster and hides the cluster column', async () => {
    const { el, lists } = await setup(Role.OPERATOR, 'k1');
    expect(lists.at(-1)?.clusterId).toBe('k1');
    expect(el.querySelector('thead')?.textContent).not.toContain(T.spalten.cluster);
  });

  it('lets admins list the tokens of all users', async () => {
    const { el, fixture, lists } = await setup(Role.ADMIN);
    const toggle = el.querySelector<HTMLButtonElement>(
      'z-toggle [role="switch"], z-toggle button, z-toggle input',
    )!;
    toggle.click();
    await settle(fixture, 6);
    expect(lists.at(-1)?.allUsers).toBe(true);
    expect(el.querySelector('thead')?.textContent).toContain(T.spalten.benutzer);
    expect(el.textContent).toContain(T.titelAlle);
  });

  it('revokes a token after confirmation', async () => {
    const { el, fixture, revoked, toast, dialog } = await setup(Role.READONLY);
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.widerrufenLabel('CI')}"]`)!.click();
    await settle(fixture, 6);
    expect(dialog.confirm).toHaveBeenCalled();
    expect(revoked).toEqual(['t2']);
    expect(toast.success).toHaveBeenCalledWith(T.widerrufenOk('CI'));
    expect(rows(el)).toHaveLength(1);
  });

  it('keeps the token when the confirmation is declined', async () => {
    const { el, fixture, revoked, dialog } = await setup(Role.READONLY);
    dialog.confirm.mockReturnValue(of(false));
    buttonByText(el.querySelector<HTMLElement>('[data-testid="token-row"]')!, T.widerrufen).click();
    await settle(fixture);
    expect(revoked).toEqual([]);
  });

  it('toggles includeEnded, reloads on reloadKey and hides revoke on ended tokens', async () => {
    const { el, fixture, lists } = await setup(Role.READONLY, '', { endedToken: true });
    const toggle = el.querySelector<HTMLButtonElement>(
      'z-toggle [role="switch"], z-toggle button, z-toggle input',
    )!;
    toggle.click();
    await settle(fixture, 6);
    expect(lists.at(-1)?.includeEnded).toBe(true);
    expect(el.querySelector(`[aria-label="${T.widerrufenLabel('Old')}"]`)).toBeNull();

    const before = lists.length;
    fixture.componentRef.setInput('reloadKey', 1);
    await settle(fixture, 6);
    expect(lists.length).toBeGreaterThan(before);
  });

  it('shows empty state, load error retry and revoke failure toast', async () => {
    const emptySetup = await setup(Role.OPERATOR, '', { empty: true });
    expect(emptySetup.el.textContent).toContain(T.leerTitel);
    emptySetup.fixture.destroy();
    TestBed.resetTestingModule();

    const errSetup = await setup(Role.ADMIN, '', { failList: true });
    expect(errSetup.el.textContent).toContain(T.ladeFehler);
    errSetup.recoverList();
    buttonByText(errSetup.el, TEXTE.kubernetes.erneutLaden).click();
    await settle(errSetup.fixture, 6);
    expect(rows(errSetup.el)).toHaveLength(2);
    errSetup.fixture.destroy();
    TestBed.resetTestingModule();

    const failRevokeSetup = await setup(Role.OPERATOR, '', { failRevoke: true });
    failRevokeSetup.el
      .querySelector<HTMLButtonElement>(`[aria-label="${T.widerrufenLabel('CI')}"]`)!
      .click();
    await settle(failRevokeSetup.fixture, 6);
    expect(failRevokeSetup.toast.error).toHaveBeenCalledTimes(1);
    expect(failRevokeSetup.toast.success).not.toHaveBeenCalled();
  });
});
