import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  FirewallService,
  type ApplyFirewallRequest,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { StepUp } from '../../shared/step-up/step-up';
import { ApplyDialog, type ApplyDialogData } from './apply-dialog';
import { find, settle, typeInto } from './spec-helpers';
import { testPlan, testRuleset, testWarning } from './testing';
import { TEXTE } from '../../i18n/texte';

const D = TEXTE.firewall.anwendenDialog;

interface Options {
  warnings?: boolean;
  applyError?: ConnectError;
  totpError?: ConnectError;
}

async function setup(options: Options = {}) {
  const requests: ApplyFirewallRequest[] = [];
  const ref = { close: vi.fn() };
  const redirect = { sessionExpired: vi.fn() };
  const session = {
    verifyTotp: vi.fn(async () => {
      if (options.totpError) {
        throw options.totpError;
      }
    }),
  };
  const transport = createRouterTransport((router) =>
    router.service(FirewallService, {
      applyFirewall: (req) => {
        requests.push(req);
        if (options.applyError) {
          throw options.applyError;
        }
        return { applyId: 'apply-9', jobId: 'job-9', warnings: [] };
      },
    }),
  );
  const data: ApplyDialogData = {
    serverId: 'srv-1',
    serverName: 'web-01',
    source: { ruleset: testRuleset() },
    plan: testPlan(
      options.warnings ? { warnings: [testWarning()], requiresConfirmation: true } : {},
    ),
    expectedCurrentHash: 'abc',
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: Session, useValue: session },
      { provide: AuthRedirect, useValue: redirect },
      { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
    ],
  });
  const fixture = TestBed.createComponent(ApplyDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    find<HTMLFormElement>(el, 'form').dispatchEvent(new Event('submit'));
    await settle(fixture, 8);
  };
  return { fixture, el, ref, redirect, session, requests, submit };
}

describe('ApplyDialog', () => {
  it('explains the rollback and applies without warnings', async () => {
    const { el, ref, session, requests, submit } = await setup();
    expect(el.querySelector('[data-testid="rollback-explanation"]')?.textContent).toContain(
      'stellt der Agent den vorherigen Regelsatz selbst wieder her',
    );
    expect(el.querySelector('#fw-apply-name')).toBeNull();
    expect(el.querySelector('#fw-apply-totp')).toBeNull();
    expect(find<HTMLSelectElement>(el, '#fw-apply-rollback').value).toBe('60');
    typeInto(find(el, '#fw-apply-rollback'), '300');
    await submit();
    expect(session.verifyTotp).not.toHaveBeenCalled();
    expect(requests).toHaveLength(1);
    expect(requests[0]).toEqual(
      expect.objectContaining({
        serverId: 'srv-1',
        rollbackAfterSeconds: 300,
        force: false,
        confirmName: '',
        expectedCurrentHash: 'abc',
      }),
    );
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ applyId: 'apply-9' }));
  });

  it('requires the server name and a fresh TOTP code when there are warnings', async () => {
    const { fixture, el, ref, session, requests, submit } = await setup({ warnings: true });
    expect(el.querySelector('[data-testid="apply-warnings"]')?.textContent).toContain(
      'SSH wird für alle Adressen blockiert.',
    );
    expect(find(el, '[data-testid="apply-confirm"]').textContent).toContain(D.trotzdemAnwenden);

    await submit();
    expect(requests).toHaveLength(0);
    expect(el.textContent).toContain(D.nameFehlt);
    expect(el.textContent).toContain(D.totpFehlt);

    typeInto(find(el, '#fw-apply-name'), 'web-02');
    typeInto(find(el, '#fw-apply-totp'), '12');
    await settle(fixture);
    await submit();
    expect(el.textContent).toContain(D.nameFalsch);
    expect(el.textContent).toContain(D.totpFormat);

    typeInto(find(el, '#fw-apply-name'), 'web-01');
    typeInto(find(el, '#fw-apply-totp'), '123456');
    await settle(fixture);
    await submit();
    expect(session.verifyTotp).toHaveBeenCalledWith('123456');
    expect(requests[0]).toEqual(expect.objectContaining({ force: true, confirmName: 'web-01' }));
    expect(ref.close).toHaveBeenCalled();
  });

  it('keeps the dialog open when the TOTP code is rejected', async () => {
    const { fixture, el, ref, redirect, requests, submit } = await setup({
      warnings: true,
      totpError: new ConnectError('invalid credentials', Code.Unauthenticated),
    });
    typeInto(find(el, '#fw-apply-name'), 'web-01');
    typeInto(find(el, '#fw-apply-totp'), '000000');
    await settle(fixture);
    await submit();
    expect(requests).toHaveLength(0);
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(el.textContent).toContain(D.totpFalsch);
  });

  it.each([
    'not authenticated',
    'second factor required',
    'session expired',
    '',
  ])('closes and redirects to login when the session expired (%s)', async (message) => {
    const { fixture, el, ref, redirect, requests, submit } = await setup({
      warnings: true,
      totpError: new ConnectError(message, Code.Unauthenticated),
    });
    typeInto(find(el, '#fw-apply-name'), 'web-01');
    typeInto(find(el, '#fw-apply-totp'), '000000');
    await settle(fixture);
    await submit();
    expect(requests).toHaveLength(0);
    expect(ref.close).toHaveBeenCalledWith();
    expect(redirect.sessionExpired).toHaveBeenCalledTimes(1);
    expect(el.textContent).not.toContain(D.totpFalsch);
  });

  it('shows a refused apply in the dialog', async () => {
    const { el, ref, submit } = await setup({
      applyError: new ConnectError(
        'another firewall change of this server is in progress',
        Code.FailedPrecondition,
      ),
    });
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="apply-error"]')?.textContent).toContain(
      TEXTE.firewall.fehler.laeuft,
    );
  });
});
